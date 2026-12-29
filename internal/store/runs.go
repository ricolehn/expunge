package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/ricolehn/expunge/internal/person"
)

// State is where a run stands.
type State string

// The states of a run, in order.
const (
	StateDraft     State = "draft"
	StateQueued    State = "queued"
	StateSending   State = "sending"
	StateWaiting   State = "waiting"
	StateComplete  State = "complete"
	StateCancelled State = "cancelled"
	StateDeleted   State = "deleted"
)

// Running reports whether the run still has something ahead of it.
func (s State) Running() bool { return s == StateQueued || s == StateSending || s == StateWaiting }

// Run is one person's run.
type Run struct {
	ID            string
	Tag           string // the part after the + in the address answers go to
	State         State
	DryRun        bool
	Details       person.Details
	US            bool // also contact US companies
	SignedName    string
	Authorization string

	CreatedAt   time.Time
	SubmittedAt time.Time
	ConfirmedAt time.Time
	USChosenAt  time.Time
	SignedAt    time.Time
	QueuedAt    time.Time
	StartedAt   time.Time
	SentAt      time.Time // the last request went out
	FinishedAt  time.Time // complete or cancelled
	ReadAt      time.Time // replies were last read
	Unread      bool
	Deleting    bool
}

const runColumns = `id, tag, state, dry_run, details, us, signed_name, authorization_text, created_at, submitted_at,
	email_confirmed_at, us_chosen_at, signed_at, queued_at, started_at, sent_at, finished_at, read_at, unread, purge <> ''`

type scanner interface{ Scan(...any) error }

func scanRun(row scanner) (*Run, error) {
	var r Run
	var details string
	var created, submitted, confirmed, usChosen, signed, queued, started, sent, finished, read sql.NullInt64
	err := row.Scan(&r.ID, &r.Tag, &r.State, &r.DryRun, &details, &r.US, &r.SignedName, &r.Authorization, &created, &submitted,
		&confirmed, &usChosen, &signed, &queued, &started, &sent, &finished, &read, &r.Unread, &r.Deleting)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if details != "" {
		if err := json.Unmarshal([]byte(details), &r.Details); err != nil {
			return nil, err
		}
	}
	r.CreatedAt, r.SubmittedAt, r.ConfirmedAt, r.USChosenAt, r.SignedAt = at(created), at(submitted), at(confirmed), at(usChosen), at(signed)
	r.QueuedAt, r.StartedAt, r.SentAt, r.FinishedAt, r.ReadAt = at(queued), at(started), at(sent), at(finished), at(read)
	return &r, nil
}

// Run returns one run.
func (s *Store) Run(ctx context.Context, id string) (*Run, error) {
	return scanRun(s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id))
}

// Runs returns the runs in the given states, oldest first; no state means all
// that are not deleted.
func (s *Store) Runs(ctx context.Context, states ...State) ([]*Run, error) {
	query, args := `SELECT `+runColumns+` FROM runs WHERE state <> 'deleted'`, []any{}
	if len(states) > 0 {
		query += ` AND state IN (?` + repeat(`, ?`, len(states)-1) + `)`
		for _, st := range states {
			args = append(args, string(st))
		}
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY coalesce(started_at, queued_at, created_at), rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func repeat(s string, n int) string {
	out := ""
	for range n {
		out += s
	}
	return out
}

func runIn(tx *sql.Tx, id string) (*Run, error) {
	return scanRun(tx.QueryRow(`SELECT `+runColumns+` FROM runs WHERE id = ?`, id))
}

// ---- the draft ----

// SaveDetails stores the form while the person fills it in.
func (s *Store) SaveDetails(ctx context.Context, id string, d person.Details) error {
	doc, err := json.Marshal(d)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET details = ?, active_at = ? WHERE id = ? AND state = 'draft' AND submitted_at IS NULL AND purge = ''`,
		string(doc), s.nowMS(), id)
	return one(res, err, ErrState)
}

// Compose writes an email about a run. secret is the token for the link in a
// confirmation and empty otherwise.
type Compose func(r *Run, secret string) Message

// ErrTooMany means the person asked for too many confirmation emails.
var ErrTooMany = errors.New("too many confirmation emails")

const (
	confirmationLife   = 48 * time.Hour
	confirmationsADay  = 5
	confirmationsApart = time.Minute
)

// Submit closes the form and sends the confirmation link. From here on the
// details are only shown masked.
func (s *Store) Submit(ctx context.Context, id string, compose Compose) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := runIn(tx, id)
		if err != nil {
			return err
		}
		if r.State != StateDraft || !r.SubmittedAt.IsZero() || !r.Details.Complete() {
			return ErrState
		}
		if err := oneOf(tx, ErrState, `UPDATE runs SET submitted_at = ?, active_at = ?, email = ? WHERE id = ? AND purge = ''`,
			s.nowMS(), s.nowMS(), person.NormalEmail(r.Details.Email), id); err != nil {
			return err
		}
		return s.newConfirmation(tx, id, compose)
	})
}

// ChangeEmail replaces a mistyped address and confirms the new one.
func (s *Store) ChangeEmail(ctx context.Context, id, email string, compose Compose) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := runIn(tx, id)
		if err != nil {
			return err
		}
		if r.State != StateDraft || r.SubmittedAt.IsZero() {
			return ErrState
		}
		r.Details.Email = email
		r.Details.OtherEmails = slices.DeleteFunc(r.Details.OtherEmails, func(o string) bool { return person.NormalEmail(o) == person.NormalEmail(email) })
		doc, err := json.Marshal(r.Details)
		if err != nil {
			return err
		}
		if err := oneOf(tx, ErrState, `UPDATE runs SET details = ?, email = ?, email_confirmed_at = NULL, active_at = ? WHERE id = ? AND purge = ''`,
			string(doc), person.NormalEmail(email), s.nowMS(), id); err != nil {
			return err
		}
		return s.newConfirmation(tx, id, compose)
	})
}

// ResendConfirmation sends a new link; the old one stops working.
func (s *Store) ResendConfirmation(ctx context.Context, id string, compose Compose) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := runIn(tx, id)
		if err != nil {
			return err
		}
		if r.State != StateDraft || r.SubmittedAt.IsZero() || !r.ConfirmedAt.IsZero() || r.Deleting {
			return ErrState
		}
		return s.newConfirmation(tx, id, compose)
	})
}

func (s *Store) newConfirmation(tx *sql.Tx, id string, compose Compose) error {
	r, err := runIn(tx, id)
	if err != nil {
		return err
	}
	now := s.Now()
	var today int
	var last sql.NullInt64
	if err := tx.QueryRow(`SELECT count(*), max(created_at) FROM outbox WHERE run_id = ? AND kind = ? AND created_at > ?`,
		id, KindConfirm, now.Add(-24*time.Hour).UnixMilli()).Scan(&today, &last); err != nil {
		return err
	}
	if today >= confirmationsADay || (last.Valid && now.Sub(at(last)) < confirmationsApart) {
		return ErrTooMany
	}
	if _, err := tx.Exec(`DELETE FROM confirmations WHERE run_id = ?`, id); err != nil {
		return err
	}
	// a link that hasn't gone out yet no longer works, so don't send it
	if _, err := tx.Exec(`UPDATE outbox SET next_at = NULL, recipient = '', subject = '', text = '', html = '' WHERE run_id = ? AND kind = ? AND sent_at IS NULL`, id, KindConfirm); err != nil {
		return err
	}
	secret := rand.Text() + rand.Text()
	if _, err := tx.Exec(`INSERT INTO confirmations (hash, run_id, email, expires_at) VALUES (?, ?, ?, ?)`,
		s.hash("confirmation", secret), id, person.NormalEmail(r.Details.Email), now.Add(confirmationLife).UnixMilli()); err != nil {
		return err
	}
	return s.enqueue(tx, r, KindConfirm, r.Details.Email, compose(r, secret))
}

// StartOver empties the form, for mistakes other than the email address. The
// details can't be shown again for correcting, because they are masked.
func (s *Store) StartOver(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := oneOf(tx, ErrState, `UPDATE runs SET details = '', email = '', submitted_at = NULL, email_confirmed_at = NULL, us = 0, us_chosen_at = NULL, active_at = ?
			WHERE id = ? AND state = 'draft' AND purge = ''`, s.nowMS(), id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM confirmations WHERE run_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE outbox SET next_at = NULL, recipient = '', subject = '', text = '', html = '' WHERE run_id = ?`, id)
		return err
	})
}

// Confirmation returns the run a link belongs to, without confirming it.
// Mail programs and virus scanners open links on their own, so opening it
// must not be enough.
func (s *Store) Confirmation(ctx context.Context, secret string) (*Run, error) {
	return scanRun(s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = (
		SELECT c.run_id FROM confirmations c JOIN runs r ON r.id = c.run_id AND r.email = c.email AND r.purge = ''
		WHERE c.hash = ? AND c.expires_at > ?)`, s.hash("confirmation", secret), s.nowMS()))
}

// ConfirmEmail marks the address as belonging to the person. Doing it twice
// is fine.
func (s *Store) ConfirmEmail(ctx context.Context, secret string) (*Run, error) {
	var r *Run
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var id, email string
		err := tx.QueryRow(`SELECT run_id, email FROM confirmations WHERE hash = ? AND expires_at > ?`,
			s.hash("confirmation", secret), s.nowMS()).Scan(&id, &email)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := emailFree(tx, id, email); err != nil {
			return err
		}
		if err := oneOf(tx, ErrNotFound, `UPDATE runs SET email_confirmed_at = coalesce(email_confirmed_at, ?), active_at = ? WHERE id = ? AND email = ? AND purge = ''`,
			s.nowMS(), s.nowMS(), id, email); err != nil {
			return err
		}
		r, err = runIn(tx, id)
		return err
	})
	return r, err
}

// emailFree makes sure nobody runs twice at the same time. Two runs would add
// up to more than the daily limit and write to every broker twice.
func emailFree(tx *sql.Tx, id, email string) error {
	var busy bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE email = ? AND id <> ? AND state IN ('queued','sending','waiting'))`, email, id).Scan(&busy)
	if err == nil && busy {
		return ErrEmailBusy
	}
	return err
}

// ChooseUS stores the answer to the question about US companies.
func (s *Store) ChooseUS(ctx context.Context, id string, us bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET us = ?, us_chosen_at = ?, active_at = ? WHERE id = ? AND state = 'draft' AND email_confirmed_at IS NOT NULL AND purge = ''`,
		us, s.nowMS(), s.nowMS(), id)
	return one(res, err, ErrState)
}

// Sign stores the authorization and puts the person in the queue. us is the
// choice the signed text names; it must be the stored one.
func (s *Store) Sign(ctx context.Context, id, name, text string, us bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := runIn(tx, id)
		if err != nil {
			return err
		}
		if err := emailFree(tx, id, person.NormalEmail(r.Details.Email)); err != nil {
			return err
		}
		now := s.nowMS()
		if err := oneOf(tx, ErrState, `UPDATE runs SET state = 'queued', queued_at = ?, active_at = ?, signed_at = ?, signed_name = ?, authorization_text = ?
			WHERE id = ? AND state = 'draft' AND submitted_at IS NOT NULL AND email_confirmed_at IS NOT NULL AND us = ? AND purge = ''`,
			now, now, now, name, text, id, us); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM confirmations WHERE run_id = ?`, id)
		return err
	})
}

// ChangeUS replaces the choice and the authorization that names it while the
// person is still waiting in the queue. Their place stays the same.
func (s *Store) ChangeUS(ctx context.Context, id, name, text string, us bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET us = ?, us_chosen_at = ?, signed_at = ?, signed_name = ?, authorization_text = ? WHERE id = ? AND state = 'queued' AND purge = ''`,
		us, s.nowMS(), s.nowMS(), name, text, id)
	return one(res, err, ErrState)
}

// ---- the end ----

// Cancel stops a run: nothing more is sent.
func (s *Store) Cancel(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := oneOf(tx, ErrState, `UPDATE runs SET state = 'cancelled', finished_at = ? WHERE id = ? AND state IN ('queued','sending','waiting')`, s.nowMS(), id); err != nil {
			return err
		}
		return dropMail(tx, id)
	})
}

// dropMail takes back emails to the user that haven't gone out.
func dropMail(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`DELETE FROM outbox WHERE run_id = ? AND sent_at IS NULL AND simulated = 0 AND next_at IS NOT NULL`, id)
	return err
}

// Purge is what a deletion still has to remove outside the database.
type Purge struct {
	RunID  string    `json:"-"`
	Tag    string    `json:"-"`
	Since  time.Time `json:"-"`      // nothing of this person is older
	Mailed bool      `json:"mailed"` // real emails went out for or to this person
	Emails []string  `json:"emails"`
	Name   string    `json:"name"`
}

// Delete starts deleting everything about a run and stops it at once. The
// details, the login and the texts are gone when this returns. Files and
// emails take the worker a moment; until then only what is needed to find the
// emails is kept.
func (s *Store) Delete(ctx context.Context, id string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		r, err := runIn(tx, id)
		if err != nil {
			return err
		}
		if r.State == StateDeleted || r.Deleting {
			return ErrState
		}
		p := Purge{Emails: r.Details.Emails(), Name: r.Details.FullName()}
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM outbox WHERE run_id = ? AND simulated = 0 AND (tries > 0 OR sent_at IS NOT NULL))
			OR EXISTS (SELECT 1 FROM contacts WHERE run_id = ?)`, id, id).Scan(&p.Mailed); err != nil {
			return err
		}
		doc, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE runs SET state = 'cancelled', finished_at = coalesce(finished_at, ?), purge = ?, details = '', email = '',
			signed_name = '', authorization_text = '', unread = 0 WHERE id = ?`, s.nowMS(), string(doc), id); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM sessions WHERE token_id IN (SELECT id FROM tokens WHERE run_id = ?)`,
			`DELETE FROM tokens WHERE run_id = ?`,
			`DELETE FROM confirmations WHERE run_id = ?`,
			`DELETE FROM outbox WHERE run_id = ?`,
		} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.Scrub(ctx)
}

// Purges lists the deletions that aren't finished.
func (s *Store) Purges(ctx context.Context) ([]Purge, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, tag, created_at, purge FROM runs WHERE purge <> '' ORDER BY finished_at`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Purge
	for rows.Next() {
		var p Purge
		var doc string
		var created sql.NullInt64
		if err := rows.Scan(&p.RunID, &p.Tag, &created, &doc); err != nil {
			return nil, err
		}
		p.Since = at(created)
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PurgeDone removes the rest once files and emails are gone. What stays is a
// row without anything about the person: it keeps late replies from being
// filed under somebody else.
func (s *Store) PurgeDone(ctx context.Context, id string) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`UPDATE contacts SET run_id = NULL, finished_at = coalesce(finished_at, started_at) WHERE run_id = ?`,
			`DELETE FROM requests WHERE run_id = ?`,
		} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		return oneOf(tx, ErrState, `UPDATE runs SET state = 'deleted', deleted_at = ?, purge = '', created_at = NULL, active_at = NULL, submitted_at = NULL,
			email_confirmed_at = NULL, us = 0, us_chosen_at = NULL, signed_at = NULL, queued_at = NULL, started_at = NULL, sent_at = NULL,
			finished_at = NULL, read_at = NULL WHERE id = ? AND purge <> ''`, s.nowMS(), id)
	})
	if err != nil {
		return err
	}
	return s.Scrub(ctx)
}

// Expired returns the runs whose data has been kept long enough: finished
// ones after keep, and drafts nobody touched for as long.
func (s *Store) Expired(ctx context.Context, keep time.Duration) ([]string, error) {
	before := s.Now().Add(-keep).UnixMilli()
	return s.ids(ctx, `SELECT id FROM runs WHERE purge = '' AND ((state IN ('complete','cancelled') AND finished_at <= ?) OR (state = 'draft' AND active_at <= ?))`, before, before)
}

func (s *Store) ids(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// contactMemory is how long the anonymous record of broker emails is kept. It
// tells whether an answer without a reference can only be about one person.
const contactMemory = 180 * 24 * time.Hour

// Tidy removes what nobody needs any more.
func (s *Store) Tidy(ctx context.Context) error {
	now := s.Now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			query  string
			before time.Time
		}{
			{`DELETE FROM sessions WHERE expires_at <= ?`, now},
			{`DELETE FROM confirmations WHERE expires_at <= ?`, now},
			{`DELETE FROM tokens WHERE run_id IS NULL AND coalesce(revoked_at, expires_at) <= ?`, now.Add(-30 * 24 * time.Hour)},
			{`UPDATE contacts SET person = NULL WHERE person IS NOT NULL AND finished_at <= ?`, now.Add(-24 * time.Hour)},
			{`DELETE FROM contacts WHERE run_id IS NULL AND finished_at <= ?`, now.Add(-contactMemory)},
			{`DELETE FROM outbox WHERE run_id IS NULL AND sent_at <= ?`, now.Add(-30 * 24 * time.Hour)},
		} {
			if _, err := tx.Exec(q.query, q.before.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
}
