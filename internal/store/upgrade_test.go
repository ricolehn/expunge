package store

import (
	"context"
	"database/sql"
	_ "embed"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

//go:embed testdata/v0.1.0.sql
var schema1 string

func init() { passwordRounds = 1000 }

var comments = regexp.MustCompile(`--[^\n]*`)

// layout lists every table, index and trigger without comments and spacing.
func layout(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	if err := s.each(t.Context(), func(row scanner) error {
		var name string
		var text sql.NullString
		err := row.Scan(&name, &text)
		out = append(out, name+": "+strings.Join(strings.Fields(comments.ReplaceAllString(text.String, "")), " "))
		return err
	}, `SELECT name, sql FROM sqlite_master ORDER BY name`); err != nil {
		t.Fatal(err)
	}
	return out
}

// Somebody has used v0.1.0. Afterwards the database must look like a new one,
// and nobody may lose anything.
func TestUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "expunge.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	old := &Store{db: db, secret: []byte("0123456789abcdef0123456789abcdef"), Now: time.Now}
	now := time.Now().UnixMilli()
	const day = 24 * 60 * 60 * 1000
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(schema1)
	exec(`PRAGMA user_version = 1`)
	const doc = `{"first_name":"Alice","last_name":"Test","country":"DE","email":"alice@private.example"}`
	run := func(id, state string, dry int, submitted, confirmed, signed any) {
		exec(`INSERT INTO runs (id, tag, state, dry_run, created_at, active_at, details, email, submitted_at, email_confirmed_at, signed_at, signed_name, authorization_text, finished_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'alice@private.example', ?, ?, ?, ?, ?, ?)`, id, "tag"+id, state, dry, now, now, doc, submitted, confirmed, signed, map[bool]string{true: "Alice"}[signed != nil], map[bool]string{true: "I authorize."}[signed != nil], now)
	}
	run("open", "draft", 1, nil, nil, nil)
	run("submitted", "draft", 0, now, nil, nil)
	run("confirmed", "draft", 0, now, now, nil)
	run("test", "complete", 1, now, now, now)
	run("real", "waiting", 0, now, now, now)
	token := func(id, secret string, expires int64, used, revoked, run any) {
		exec(`INSERT INTO tokens (id, hash, label, created_at, expires_at, used_at, revoked_at, run_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, old.hash("token", secret), "for "+id, now-20*day, expires, used, revoked, run)
	}
	for _, id := range []string{"open", "submitted", "confirmed", "test", "real"} {
		token(id, "SECRET"+strings.ToUpper(id), now-6*day, now-6*day, nil, id)
	}
	token("new", "SECRETNEW", now+day, nil, nil, nil)
	token("expired", "SECRETEXPIRED", now-day, nil, nil, nil)
	token("revoked", "SECRETREVOKED", now+day, nil, now, nil)
	exec(`INSERT INTO sessions (hash, token_id, expires_at) VALUES (?, 'real', ?)`, old.hash("session", "cookie"), now+day)
	for _, id := range []string{"submitted", "confirmed"} {
		exec(`INSERT INTO confirmations (hash, run_id, email, expires_at) VALUES (?, ?, 'alice@private.example', ?)`, old.hash("confirmation", id), id, now+day)
		exec(`INSERT INTO outbox (run_id, kind, recipient, subject, text, html, simulated, created_at, next_at) VALUES (?, 'confirm', 'alice@private.example', 's', 't', 'h', 0, ?, ?)`, id, now, now)
	}
	exec(`INSERT INTO contacts (run_id, broker_id, started_at) VALUES ('real', 'a', ?), ('real', 'b', ?)`, now-3*day, now-2*day)
	exec(`INSERT INTO meta (key, value) VALUES ('replies_at', '5')`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for range 2 { // the second time there is nothing left to do
		s, err := Open(path, old.secret)
		if err != nil {
			t.Fatal(err)
		}
		fresh, err := Open(filepath.Join(t.TempDir(), "new.db"), old.secret)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := layout(t, s), layout(t, fresh); !slices.Equal(got, want) {
			t.Errorf("the upgraded database looks different:\n%s\n\na new one:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		for id, works := range map[string]bool{"open": true, "submitted": true, "confirmed": true, "test": true, "real": true, "new": true, "expired": false, "revoked": false} {
			session, err := s.Login(t.Context(), "secret-"+id)
			if (err == nil) != works {
				t.Errorf("the old token %q: %v", id, err)
				continue
			}
			tok, err := s.Token(t.Context(), id)
			if err != nil || tok.Label != "for "+id {
				t.Errorf("%s: %+v, %v", id, tok, err)
			}
			if _, err := s.Login(t.Context(), tok.Link); (err == nil) != (id != "revoked") {
				t.Errorf("the new link of %q: %v", id, err)
			}
			if !works {
				continue
			}
			r, err := s.Session(t.Context(), session)
			if err != nil || r.Link != tok.Link || (id != "new") != (r.Details.FirstName == "Alice") {
				t.Errorf("%s leads to %+v, %v", id, r, err)
			}
		}
		for _, id := range []string{"submitted", "confirmed"} {
			r, err := s.Run(t.Context(), id)
			if err != nil || r.Editable() || r.Unconfirmed() || !r.ConfirmedAt.IsZero() {
				t.Errorf("a draft in between: %+v, %v", r, err)
			}
			if _, err := s.ConfirmEmail(context.Background(), id); err == nil {
				t.Error("an old confirmation link starts a run that isn't signed")
			}
		}
		if _, err := s.DueMail(t.Context()); err == nil {
			t.Error("an email with a dead link would go out")
		}
		if first, err := s.MetaTime(t.Context(), MetaFirstRequest); err != nil || first.UnixMilli() != now-3*day {
			t.Errorf("first request %v, %v", first, err)
		}
		if v, _ := s.Meta(t.Context(), "replies_at"); v != "5" {
			t.Errorf("meta %q", v)
		}
		if _, err := s.ReplaceToken(t.Context(), "expired"); err != nil {
			t.Error(err)
		}
		_, _ = s.Close(), fresh.Close()
	}
}
