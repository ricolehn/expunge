package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// MarkUnread notes that new mail was filed for a run.
func (s *Store) MarkUnread(ctx context.Context, runID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET unread = 1 WHERE id = ? AND state IN ('sending','waiting')`, runID)
	return err
}

// MarkRead notes that Delistd has read everything filed before t.
func (s *Store) MarkRead(ctx context.Context, runID string, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET unread = 0, read_at = ? WHERE id = ?`, t.UnixMilli(), runID)
	return err
}

// Reply is what is known about one broker's answers.
type Reply struct {
	BrokerID  string
	Result    string
	ResultURL string
}

// SaveReplies stores the current group of each broker of a run.
func (s *Store) SaveReplies(ctx context.Context, runID string, replies []Reply) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, r := range replies {
			if _, err := tx.Exec(`UPDATE requests SET result = ?, result_url = ? WHERE run_id = ? AND broker_id = ?`, r.Result, r.ResultURL, runID, r.BrokerID); err != nil {
				return err
			}
		}
		return nil
	})
}

// NewLink stores the newest confirmation link of a broker. A link that is
// already known keeps its state.
func (s *Store) NewLink(ctx context.Context, runID, brokerID, url string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET link_url = ?, link_state = 'new', link_tries = 0, link_at = NULL WHERE run_id = ? AND broker_id = ? AND link_url <> ?`,
		url, runID, brokerID, url)
	return err
}

// LinkTried stores the outcome of opening a link.
func (s *Store) LinkTried(ctx context.Context, runID, brokerID string, state LinkState) error {
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET link_state = ?, link_tries = link_tries + 1, link_at = ? WHERE run_id = ? AND broker_id = ?`,
		string(state), s.nowMS(), runID, brokerID)
	return err
}

// Totals is the anonymous result of a complete run.
type Totals struct {
	Runs, Contacted, Deleted, NoData, Rejected, NoResponse, Skipped, Open, NotDelivered int
}

// Complete ends a run that was waiting for replies, writes the summary email
// and keeps the anonymous numbers.
func (s *Store) Complete(ctx context.Context, runID string, t Totals, compose Compose) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.Now()
		if err := oneOf(tx, ErrState, `UPDATE runs SET state = 'complete', finished_at = ?, unread = 0 WHERE id = ? AND state = 'waiting' AND purge = ''`, now.UnixMilli(), runID); err != nil {
			return err
		}
		r, err := s.runIn(tx, runID)
		if err != nil {
			return err
		}
		if !r.DryRun {
			if _, err := tx.Exec(`INSERT INTO totals (year, contacted, deleted, no_data, rejected, no_response, skipped, open, not_delivered) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				now.Year(), t.Contacted, t.Deleted, t.NoData, t.Rejected, t.NoResponse, t.Skipped, t.Open, t.NotDelivered); err != nil {
				return err
			}
		}
		return s.enqueue(tx, r, KindSummary, r.Details.Email, compose(r, ""))
	})
}

// AllTotals adds up the anonymous numbers of every complete run.
func (s *Store) AllTotals(ctx context.Context) (Totals, error) {
	var t Totals
	err := s.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(contacted),0), coalesce(sum(deleted),0), coalesce(sum(no_data),0), coalesce(sum(rejected),0),
		coalesce(sum(no_response),0), coalesce(sum(skipped),0), coalesce(sum(open),0), coalesce(sum(not_delivered),0) FROM totals`).
		Scan(&t.Runs, &t.Contacted, &t.Deleted, &t.NoData, &t.Rejected, &t.NoResponse, &t.Skipped, &t.Open, &t.NotDelivered)
	return t, err
}

// Folder is how far a mailbox folder has been sorted.
type Folder struct{ Validity, LastUID uint32 }

// Folder returns the position in a mailbox folder.
func (s *Store) Folder(ctx context.Context, name string) (Folder, error) {
	var f Folder
	err := s.db.QueryRowContext(ctx, `SELECT validity, last_uid FROM folders WHERE name = ?`, name).Scan(&f.Validity, &f.LastUID)
	if err == sql.ErrNoRows {
		return Folder{}, nil
	}
	return f, err
}

// SetFolder stores the position in a mailbox folder.
func (s *Store) SetFolder(ctx context.Context, name string, f Folder) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO folders (name, validity, last_uid) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET validity = excluded.validity, last_uid = excluded.last_uid`, name, f.Validity, f.LastUID)
	return err
}

// Directory says whose mail is whose. An empty run ID in Senders means that
// answers from there could be about several people.
type Directory struct {
	Tags       map[string]string // plus-tag to run; deleted runs map to ""
	MessageIDs map[string]string // of our letters, without angle brackets
	Senders    map[string]string // broker addresses and domains to run
}

// Directory collects what the mail sorter needs. domains returns the senders
// of a broker that only deleted runs have contacted.
func (s *Store) Directory(ctx context.Context, domains func(brokerID string) []string) (*Directory, error) {
	d := &Directory{Tags: map[string]string{}, MessageIDs: map[string]string{}, Senders: map[string]string{}}
	err := s.each(ctx, func(row scanner) error {
		var tag, id string
		var gone bool
		if err := row.Scan(&tag, &id, &gone); err != nil {
			return err
		}
		if gone {
			id = ""
		}
		d.Tags[tag] = id
		return nil
	}, `SELECT tag, id, state = 'deleted' OR purge <> '' FROM runs`)
	if err != nil {
		return nil, err
	}

	live := map[string]int{} // how many current runs contacted a broker
	err = s.each(ctx, func(row scanner) error {
		var run, broker, messageID, senders string
		if err := row.Scan(&run, &broker, &messageID, &senders); err != nil {
			return err
		}
		if id := strings.Trim(messageID, "<> "); id != "" {
			d.MessageIDs[strings.ToLower(id)] = run
		}
		live[broker]++
		for _, from := range strings.Fields(senders) {
			who := run
			if other, seen := d.Senders[from]; seen && other != run {
				who = ""
			}
			d.Senders[from] = who
		}
		return nil
	}, `SELECT q.run_id, q.broker_id, q.message_id, q.domains FROM requests q JOIN runs r ON r.id = q.run_id
		WHERE r.dry_run = 0 AND r.purge = '' AND q.state IN ('sent','unconfirmed','sending')`)
	if err != nil {
		return nil, err
	}

	// A broker that was also contacted for somebody whose data is deleted by
	// now may be answering about them.
	err = s.each(ctx, func(row scanner) error {
		var broker string
		var n int
		if err := row.Scan(&broker, &n); err != nil {
			return err
		}
		if n > live[broker] {
			for _, from := range domains(broker) {
				d.Senders[from] = ""
			}
		}
		return nil
	}, `SELECT broker_id, count(*) FROM contacts WHERE coalesce(delivered, 1) = 1 AND started_at > ? GROUP BY broker_id`, s.Now().Add(-ContactMemory).UnixMilli())
	return d, err
}

func (s *Store) each(ctx context.Context, f func(scanner) error, query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
