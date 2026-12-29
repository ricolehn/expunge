package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// sessionLife is how long a browser stays logged in after the personal link
// was opened: long enough for a whole run.
const sessionLife = 90 * 24 * time.Hour

// SessionLife is the same for the cookie.
const SessionLife = sessionLife

// Token is one person's access: the personal link and the run it leads to.
type Token struct {
	ID        string
	Label     string // whom the admin made it for
	Link      string // the secret part of the personal link
	CreatedAt time.Time
	RevokedAt time.Time
	RunID     string // empty until the person has entered something
	RunState  State
}

// Status describes the token in one word.
func (t Token) Status() string {
	switch {
	case !t.RevokedAt.IsZero():
		return "revoked"
	case t.RunID != "":
		return "used"
	}
	return "new"
}

// link is the secret part of a personal link: 130 bits that nobody can compute
// without EXPUNGE_SECRET.
func (s *Store) link(id string, version int) string {
	return base32.StdEncoding.EncodeToString(s.hash("link", id+"\x00"+strconv.Itoa(version)))[:26]
}

// deriveLinks stores the fingerprint of every link again.
func (s *Store) deriveLinks(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, version FROM tokens`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	versions := map[string]int{}
	for rows.Next() {
		var id string
		var version int
		if err := rows.Scan(&id, &version); err != nil {
			return err
		}
		versions[id] = version
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, version := range versions {
		if _, err := tx.Exec(`UPDATE tokens SET hash = ? WHERE id = ?`, s.hash("token", s.link(id, version)), id); err != nil {
			return err
		}
	}
	return nil
}

var pastedLink = regexp.MustCompile(`(?i)/t/([a-z2-7]+)`)

// normalToken finds the secret in a whole pasted link, and undoes what happens
// to it when people copy it by hand. The alphabet has no 0, 1 or 8.
func normalToken(s string) string {
	if m := pastedLink.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	return strings.NewReplacer("-", "", " ", "", "\t", "", "0", "O", "1", "I", "8", "B").Replace(strings.ToUpper(strings.TrimSpace(s)))
}

// CreateToken makes a personal link for somebody.
func (s *Store) CreateToken(ctx context.Context, label string) (Token, error) {
	t := Token{ID: shortID(6), Label: label, CreatedAt: s.Now()}
	t.Link = s.link(t.ID, 1)
	_, err := s.db.ExecContext(ctx, `INSERT INTO tokens (id, hash, label, created_at) VALUES (?, ?, ?, ?)`, t.ID, s.hash("token", t.Link), label, t.CreatedAt.UnixMilli())
	return t, err
}

func (s *Store) tokens(ctx context.Context, where string, args ...any) ([]Token, error) {
	var out []Token
	err := s.each(ctx, func(row scanner) error {
		var t Token
		var version int
		var created, revoked sql.NullInt64
		if err := row.Scan(&t.ID, &version, &t.Label, &created, &revoked, &t.RunID, &t.RunState); err != nil {
			return err
		}
		t.Link, t.CreatedAt, t.RevokedAt = s.link(t.ID, version), at(created), at(revoked)
		out = append(out, t)
		return nil
	}, `SELECT t.id, t.version, t.label, t.created_at, t.revoked_at, coalesce(t.run_id, ''), coalesce(r.state, '')
		FROM tokens t LEFT JOIN runs r ON r.id = t.run_id WHERE `+where+` ORDER BY t.created_at, t.rowid`, args...)
	return out, err
}

// gone are the links that only say that everything is deleted.
const gone = `(r.id IS NOT NULL AND (r.state = 'deleted' OR r.purge <> ''))`

// Tokens lists the links of everybody whose data isn't deleted, oldest first.
func (s *Store) Tokens(ctx context.Context) ([]Token, error) {
	return s.tokens(ctx, `NOT `+gone)
}

// Token returns one of them.
func (s *Store) Token(ctx context.Context, id string) (Token, error) {
	all, err := s.tokens(ctx, `t.id = ? AND NOT `+gone, id)
	if err == nil && len(all) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		return Token{}, err
	}
	return all[0], nil
}

// RevokeToken stops a link and logs the person out. A run that has started
// goes on; the admin can cancel it separately.
func (s *Store) RevokeToken(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := oneOf(tx, ErrNotFound, `UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, s.nowMS(), id); err != nil {
			return err
		}
		return lockOut(tx, id)
	})
}

// lockOut closes the ways that whoever had the old link still has: a browser
// that is logged in, and a confirmation email, which may have gone to an
// address of their own.
func lockOut(tx *sql.Tx, id string) error {
	if _, err := tx.Exec(`DELETE FROM sessions WHERE token_id = ?`, id); err != nil {
		return err
	}
	var run string
	err := tx.QueryRow(`SELECT r.id FROM tokens t JOIN runs r ON r.id = t.run_id WHERE t.id = ? AND r.state = 'draft'`, id).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return dropConfirmation(tx, run)
}

// ReplaceToken gives somebody a new link, because the old one got into the
// wrong hands or was revoked. The person and the run stay the same.
func (s *Store) ReplaceToken(ctx context.Context, id string) (Token, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var version int
		err := tx.QueryRow(`SELECT version FROM tokens WHERE id = ?`, id).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		version++
		if _, err := tx.Exec(`UPDATE tokens SET version = ?, hash = ?, old_hash = NULL, revoked_at = NULL WHERE id = ?`, version, s.hash("token", s.link(id, version)), id); err != nil {
			return err
		}
		return lockOut(tx, id)
	})
	if err != nil {
		return Token{}, err
	}
	return s.Token(ctx, id)
}

// RemoveToken forgets an invitation that nobody has used.
func (s *Store) RemoveToken(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE id = ? AND run_id IS NULL`, id)
	return one(res, err, ErrState)
}

// Login starts a session for whoever has a personal link. It works again and
// again, for as long as nobody revokes the link. Nothing else happens, because
// messengers and virus scanners open links too.
func (s *Store) Login(ctx context.Context, link string) (session string, err error) {
	session = rand.Text() + rand.Text()
	// In a single step, so that nobody gets in with a link that is being
	// replaced at this moment.
	res, err := s.db.ExecContext(ctx, `INSERT INTO sessions (hash, token_id, expires_at) SELECT ?1, id, ?2 FROM tokens WHERE (hash = ?3 OR old_hash = ?3) AND revoked_at IS NULL`,
		s.hash("session", session), s.Now().Add(sessionLife).UnixMilli(), s.hash("token", normalToken(link)))
	if err := one(res, err, ErrToken); err != nil {
		return "", err
	}
	return session, nil
}

// Session returns the run a session belongs to. Before somebody has entered
// anything, that is an empty draft without an ID, which isn't stored.
func (s *Store) Session(ctx context.Context, session string) (*Run, error) {
	var token string
	var version int
	var run sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT t.id, t.version, t.run_id FROM sessions s JOIN tokens t ON t.id = s.token_id
		WHERE s.hash = ? AND s.expires_at > ? AND t.revoked_at IS NULL`, s.hash("session", session), s.nowMS()).Scan(&token, &version, &run)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !run.Valid {
		return &Run{Token: token, Link: s.link(token, version), State: StateDraft}, nil
	}
	return s.Run(ctx, run.String)
}

// Logout ends a session.
func (s *Store) Logout(ctx context.Context, session string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash = ?`, s.hash("session", session))
	return err
}
