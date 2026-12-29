package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Kinds of email Expunge writes itself.
const (
	KindConfirm = "confirm"
	KindQueued  = "queued"
	KindStarted = "started"
	KindSummary = "summary"
	KindAdmin   = "admin"
)

// Message is the content of an email.
type Message struct{ Subject, Text, HTML string }

// Mail is an email to a user or the admin.
type Mail struct {
	ID        int64
	RunID     string
	Tag       string // of the run, empty for the admin
	Kind      string
	To        string
	Tries     int
	CreatedAt time.Time
	Message
}

// Name identifies the email in its Message-ID. It is the same on every
// attempt and starts with the person's tag, which is how a deletion finds the
// copy in the sent folder.
func (m Mail) Name() string {
	tag := m.Tag
	if tag == "" {
		tag = KindAdmin
	}
	return fmt.Sprintf("%s.%d.%d", tag, m.ID, m.CreatedAt.UnixMilli())
}

// enqueue stores an email together with the change it reports, so that it is
// sent if and only if the change happened. Emails of a dry run are only shown.
func (s *Store) enqueue(tx *sql.Tx, r *Run, kind, to string, m Message) error {
	now := s.nowMS()
	next := any(now)
	if r.DryRun {
		next = nil
	}
	_, err := tx.Exec(`INSERT INTO outbox (run_id, kind, recipient, subject, text, html, simulated, created_at, next_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, kind, to, m.Subject, m.Text, m.HTML, r.DryRun, now, next)
	return err
}

// NotifyAdmin writes to the admin, at most once a day for each topic.
func (s *Store) NotifyAdmin(ctx context.Context, to, topic string, m Message) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		key := "admin-notice-" + topic
		var last sql.NullString
		err := tx.QueryRow(`SELECT value FROM meta WHERE key = ? AND CAST(value AS INTEGER) > ?`, key, s.Now().Add(-24*time.Hour).UnixMilli()).Scan(&last)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		now := s.nowMS()
		if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, fmt.Sprint(now)); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO outbox (kind, recipient, subject, text, html, simulated, created_at, next_at) VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
			KindAdmin, to, m.Subject, m.Text, m.HTML, now, now)
		return err
	})
}

const mailColumns = `o.id, coalesce(o.run_id, ''), coalesce(r.tag, ''), o.kind, o.recipient, o.tries, o.created_at, o.subject, o.text, o.html
	FROM outbox o LEFT JOIN runs r ON r.id = o.run_id`

func scanMail(row scanner) (Mail, error) {
	var m Mail
	var created int64
	err := row.Scan(&m.ID, &m.RunID, &m.Tag, &m.Kind, &m.To, &m.Tries, &created, &m.Subject, &m.Text, &m.HTML)
	m.CreatedAt = time.UnixMilli(created)
	return m, err
}

// DueMail returns the next email to send, or ErrNotFound.
func (s *Store) DueMail(ctx context.Context) (Mail, error) {
	m, err := scanMail(s.db.QueryRowContext(ctx, `SELECT `+mailColumns+` WHERE o.next_at <= ? AND o.simulated = 0 ORDER BY o.next_at, o.id LIMIT 1`, s.nowMS()))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// MailTrying notes that an email is about to go out. A deletion that comes in
// between then knows that there may be a copy in the mailbox.
func (s *Store) MailTrying(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE outbox SET tries = tries + 1 WHERE id = ? AND next_at IS NOT NULL`, id)
	return one(res, err, ErrNotFound)
}

// MailSent forgets the content of an email that went out.
func (s *Store) MailSent(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET sent_at = ?, next_at = NULL, recipient = '', subject = '', text = '', html = '' WHERE id = ?`, s.nowMS(), id)
	return err
}

// MailFailed plans the next attempt, or none if next is the zero time.
func (s *Store) MailFailed(ctx context.Context, id int64, next time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET next_at = ? WHERE id = ?`, msOrNull(next), id)
	return err
}

// ShownMail lists the emails of a dry run, newest first.
func (s *Store) ShownMail(ctx context.Context, runID string) ([]Mail, error) {
	var out []Mail
	err := s.each(ctx, func(row scanner) error {
		m, err := scanMail(row)
		out = append(out, m)
		return err
	}, `SELECT `+mailColumns+` WHERE o.run_id = ? AND o.simulated = 1 AND o.subject <> '' ORDER BY o.id DESC`, runID)
	return out, err
}
