package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/person"
)

// QueuePosition is the person's place in the queue, starting at 1, or 0 if
// they aren't waiting.
func (s *Store) QueuePosition(ctx context.Context, id string) (int, error) {
	return queuePosition(s.db.QueryRowContext(ctx, queuePositionQuery, id))
}

const queuePositionQuery = `SELECT count(*) FROM runs me JOIN runs o ON o.state = 'queued' AND (o.queued_at, o.rowid) <= (me.queued_at, me.rowid)
	WHERE me.id = ? AND me.state = 'queued'`

func queuePosition(row scanner) (int, error) {
	var n int
	err := row.Scan(&n)
	return n, err
}

// Promote starts the run at the head of the queue if fewer than max people
// are being sent for. plan picks its brokers, which are fixed from then on.
// It returns nil if nobody can start.
//
// While only dry runs are allowed, real runs keep their places and wait
// without holding up anyone's dry run.
func (s *Store) Promote(ctx context.Context, max int, dryOnly bool, plan func(*Run) []brokers.Broker, compose Compose) (*Run, error) {
	var started *Run
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var active int
		if err := tx.QueryRow(`SELECT count(*) FROM runs WHERE state = 'sending' AND (dry_run = 1 OR NOT ?)`, dryOnly).Scan(&active); err != nil || active >= max {
			return err
		}
		r, err := s.scanRun(tx.QueryRow(`SELECT `+runColumns+` FROM runs WHERE state = 'queued' AND purge = '' AND (dry_run = 1 OR NOT ?) ORDER BY queued_at, rowid LIMIT 1`, dryOnly))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		list := plan(r)
		if len(list) == 0 {
			return errors.New("no broker matches this person's country and choices")
		}
		for i, b := range list {
			if _, err := tx.Exec(`INSERT INTO requests (run_id, broker_id, position, name, website, opt_out_url, domains, us) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				r.ID, b.ID, i, b.Name, b.Website, b.OptOutURL, strings.Join(b.Senders(), " "), b.US()); err != nil {
				return err
			}
		}
		if err := oneOf(tx, ErrState, `UPDATE runs SET state = 'sending', started_at = ? WHERE id = ? AND state = 'queued'`, s.nowMS(), r.ID); err != nil {
			return err
		}
		if err := dropMail(tx, r.ID); err != nil { // a queue notice that hasn't gone out is outdated now
			return err
		}
		if started, err = s.runIn(tx, r.ID); err != nil {
			return err
		}
		return s.enqueue(tx, started, KindStarted, r.Details.Email, compose(started, ""))
	})
	if err != nil {
		return nil, err
	}
	return started, nil
}

// NotifyQueued writes the "you are in the queue" email to everyone who is
// still waiting and hasn't had it.
func (s *Store) NotifyQueued(ctx context.Context, compose func(r *Run, position int) Message) error {
	ids, err := s.ids(ctx, `SELECT id FROM runs r WHERE state = 'queued' AND purge = '' AND NOT EXISTS (SELECT 1 FROM outbox WHERE run_id = r.id AND kind = ?) ORDER BY queued_at, rowid`, KindQueued)
	if err != nil {
		return err
	}
	for _, id := range ids {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			r, err := s.runIn(tx, id)
			if err != nil || r.State != StateQueued {
				return err
			}
			pos, err := queuePosition(tx.QueryRow(queuePositionQuery, id))
			if err != nil {
				return err
			}
			return s.enqueue(tx, r, KindQueued, r.Details.Email, compose(r, pos))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// RequestState is what happened to the email to one broker.
type RequestState string

// The states of a request.
const (
	RequestPlanned     RequestState = "planned"
	RequestSending     RequestState = "sending"     // the intent is recorded, the outcome isn't
	RequestSent        RequestState = "sent"        // the mail server took it
	RequestUnconfirmed RequestState = "unconfirmed" // it may have gone out, so it is never sent again
	RequestFailed      RequestState = "failed"      // certainly not delivered, and not tried again
)

// LinkState is what happened to a confirmation link.
type LinkState string

// The states of a confirmation link.
const (
	LinkNone     LinkState = ""
	LinkNew      LinkState = "new"
	LinkAccepted LinkState = "accepted"
	LinkFailed   LinkState = "failed"
)

// Request is one broker of a run.
type Request struct {
	RunID      string
	BrokerID   string
	Name       string
	Website    string
	OptOutURL  string
	Senders    []string // the address and the domains answers come from
	US         bool
	State      RequestState
	Tries      int
	Records    int // attempts Delistd had on record after the last outcome
	FinishedAt time.Time
	MessageID  string
	Result     string // group in the summary, empty while there is none
	ResultURL  string
	LinkURL    string
	LinkState  LinkState
	LinkTries  int
	LinkAt     time.Time
}

const requestColumns = `run_id, broker_id, name, website, opt_out_url, domains, us, state, tries, records, finished_at, message_id, result, result_url, link_url, link_state, link_tries, link_at`

func scanRequest(row scanner) (Request, error) {
	var q Request
	var finished, link sql.NullInt64
	var senders string
	err := row.Scan(&q.RunID, &q.BrokerID, &q.Name, &q.Website, &q.OptOutURL, &senders, &q.US, &q.State, &q.Tries, &q.Records, &finished, &q.MessageID,
		&q.Result, &q.ResultURL, &q.LinkURL, &q.LinkState, &q.LinkTries, &link)
	q.FinishedAt, q.LinkAt, q.Senders = at(finished), at(link), strings.Fields(senders)
	return q, err
}

func (s *Store) requests(ctx context.Context, where string, args ...any) ([]Request, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+requestColumns+` FROM requests WHERE `+where+` ORDER BY run_id, position`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Request
	for rows.Next() {
		q, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// Requests lists the brokers of a run in sending order.
func (s *Store) Requests(ctx context.Context, runID string) ([]Request, error) {
	return s.requests(ctx, `run_id = ?`, runID)
}

// InFlight lists requests whose outcome was never recorded, because the
// program stopped in between.
func (s *Store) InFlight(ctx context.Context) ([]Request, error) {
	return s.requests(ctx, `state = 'sending'`)
}

// Progress counts the requests of a run.
type Progress struct{ Total, Done int }

// Progress returns how much of a run's sending is done.
func (s *Store) Progress(ctx context.Context, runID string) (Progress, error) {
	var p Progress
	err := s.db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE state IN ('sent','unconfirmed','failed')) FROM requests WHERE run_id = ?`, runID).Scan(&p.Total, &p.Done)
	return p, err
}

// MetaFirstRequest is when the first real request went out. The daily limit
// rises from then on.
const MetaFirstRequest = "first_request_at"

// Limits are the numbers of broker emails allowed in any 24 hours.
type Limits struct{ PerPerson, Total int }

// Reasons why no email may be sent right now.
var (
	ErrPersonLimit = errors.New("the person's daily limit is used up")
	ErrTotalLimit  = errors.New("the account's daily limit is used up")
	ErrNothingDue  = errors.New("no broker is due")
)

// Claim picks the next broker of a run and records that it is about to be
// contacted. Checking the limits and recording the intent are one step, and
// the intent is on disk before the email goes out, so neither a second
// worker nor a crash can lead to one email too many.
func (s *Store) Claim(ctx context.Context, runID string, l Limits) (*Request, error) {
	var claimed *Request
	err := s.tx(ctx, func(tx *sql.Tx) error {
		r, err := s.runIn(tx, runID)
		if err != nil {
			return err
		}
		if r.State != StateSending || r.Deleting {
			return ErrState
		}
		who := s.hash("person", person.NormalEmail(r.Details.Email))
		mine, total, err := s.recent(tx, who)
		switch {
		case err != nil:
			return err
		case mine >= l.PerPerson:
			return ErrPersonLimit
		case total >= l.Total:
			return ErrTotalLimit
		}
		now := s.nowMS()
		q, err := scanRequest(tx.QueryRow(`SELECT `+requestColumns+` FROM requests WHERE run_id = ? AND state = 'planned' AND coalesce(retry_at, 0) <= ?
			ORDER BY retry_at IS NOT NULL, position LIMIT 1`, runID, now))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNothingDue
		}
		if err != nil {
			return err
		}
		if err := oneOf(tx, ErrState, `UPDATE requests SET state = 'sending', tries = tries + 1, started_at = ?, finished_at = NULL WHERE run_id = ? AND broker_id = ? AND state = 'planned'`,
			now, runID, q.BrokerID); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO contacts (run_id, person, broker_id, started_at) VALUES (?, ?, ?, ?)`, runID, who, q.BrokerID, now); err != nil {
			return err
		}
		q.Tries++
		claimed = &q
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// recent counts the broker emails of the last 24 hours, for one person and
// for everyone. An email counts from the moment its outcome was recorded,
// which is never earlier than when it was sent, or for as long as it is under
// way. Failed attempts count too.
func (s *Store) recent(tx *sql.Tx, who []byte) (mine, total int, err error) {
	err = tx.QueryRow(`SELECT count(*) FILTER (WHERE person = ?), count(*) FROM contacts WHERE finished_at IS NULL OR finished_at > ?`,
		who, s.Now().Add(-24*time.Hour).UnixMilli()).Scan(&mine, &total)
	return mine, total, err
}

// Recent returns how many broker emails went out in the last 24 hours.
func (s *Store) Recent(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM contacts WHERE finished_at IS NULL OR finished_at > ?`, s.Now().Add(-24*time.Hour).UnixMilli()).Scan(&n)
	return n, err
}

// Outcome is what became of a claimed request.
type Outcome struct {
	State     RequestState // sent, unconfirmed, failed, or planned to try again
	MessageID string
	Records   int       // attempts Delistd has on record now
	RetryAt   time.Time // for planned
	// Untouched means the email never left the building, so the attempt
	// doesn't count.
	Untouched bool
}

// Settle records the outcome of a claimed request.
func (s *Store) Settle(ctx context.Context, runID, brokerID string, o Outcome) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.nowMS()
		if o.Untouched {
			if _, err := tx.Exec(`DELETE FROM contacts WHERE run_id = ? AND broker_id = ? AND finished_at IS NULL`, runID, brokerID); err != nil {
				return err
			}
			return oneOf(tx, ErrState, `UPDATE requests SET state = 'planned', tries = tries - 1, records = ?, started_at = NULL, retry_at = ? WHERE run_id = ? AND broker_id = ? AND state = 'sending'`,
				o.Records, msOrNull(o.RetryAt), runID, brokerID)
		}
		if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO NOTHING`, MetaFirstRequest, strconv.FormatInt(now, 10)); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE contacts SET finished_at = ?, delivered = ? WHERE run_id = ? AND broker_id = ? AND finished_at IS NULL`,
			now, o.State == RequestSent || o.State == RequestUnconfirmed, runID, brokerID); err != nil {
			return err
		}
		return oneOf(tx, ErrState, `UPDATE requests SET state = ?, records = ?, finished_at = ?, message_id = ?, retry_at = ? WHERE run_id = ? AND broker_id = ? AND state = 'sending'`,
			string(o.State), o.Records, now, o.MessageID, msOrNull(o.RetryAt), runID, brokerID)
	})
}

// DropPlanned takes a broker out of a run before it was ever contacted.
func (s *Store) DropPlanned(ctx context.Context, runID, brokerID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM requests WHERE run_id = ? AND broker_id = ? AND state = 'planned' AND tries = 0`, runID, brokerID)
	return err
}

// FinishSending moves a run on to waiting once no broker is left, which frees
// its slot. It reports whether it did.
func (s *Store) FinishSending(ctx context.Context, runID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET state = 'waiting', sent_at = (SELECT max(finished_at) FROM requests WHERE run_id = runs.id)
		WHERE id = ? AND state = 'sending' AND NOT EXISTS (SELECT 1 FROM requests WHERE run_id = runs.id AND state IN ('planned','sending'))`, runID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SimulateSending marks brokers of a dry run as done without contacting
// anyone.
func (s *Store) SimulateSending(ctx context.Context, runID string, brokerIDs []string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		r, err := s.runIn(tx, runID)
		if err != nil {
			return err
		}
		if !r.DryRun || r.State != StateSending {
			return ErrState
		}
		for _, id := range brokerIDs {
			if _, err := tx.Exec(`UPDATE requests SET state = 'sent', finished_at = ? WHERE run_id = ? AND broker_id = ? AND state = 'planned'`, s.nowMS(), runID, id); err != nil {
				return err
			}
		}
		return nil
	})
}
