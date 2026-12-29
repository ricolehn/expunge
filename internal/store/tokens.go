package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	// tokenLife is how long a token works that nobody has used.
	tokenLife = 14 * 24 * time.Hour
	// sessionLife is how long a login lasts.
	sessionLife = 24 * time.Hour
)

// Token is what the admin sees of a token. The token itself is not stored.
type Token struct {
	ID        string
	Label     string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    time.Time
	RevokedAt time.Time
	RunID     string
	RunState  State
}

// Status describes the token in one word.
func (t Token) Status(now time.Time) string {
	switch {
	case !t.RevokedAt.IsZero():
		return "revoked"
	case !t.UsedAt.IsZero():
		return "used"
	case now.After(t.ExpiresAt):
		return "expired"
	}
	return "new"
}

// newToken returns 130 random bits in groups that are easy to copy.
func newToken() string {
	t := rand.Text()
	return t[:5] + "-" + t[5:10] + "-" + t[10:15] + "-" + t[15:20] + "-" + t[20:]
}

// normalToken undoes what happens to a token when people copy it by hand. The
// alphabet has no 0, 1 or 8.
func normalToken(s string) string {
	return strings.NewReplacer("-", "", " ", "", "\t", "", "0", "O", "1", "I", "8", "B").Replace(strings.ToUpper(strings.TrimSpace(s)))
}

// CreateToken makes a token for one person. The second result is the token,
// which can't be read again later.
func (s *Store) CreateToken(ctx context.Context, label string) (Token, string, error) {
	now := s.Now()
	t := Token{ID: shortID(6), Label: label, CreatedAt: now, ExpiresAt: now.Add(tokenLife)}
	secret := newToken()
	_, err := s.db.ExecContext(ctx, `INSERT INTO tokens (id, hash, label, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		t.ID, s.hash("token", normalToken(secret)), label, t.CreatedAt.UnixMilli(), t.ExpiresAt.UnixMilli())
	return t, secret, err
}

// Tokens lists all tokens, oldest first.
func (s *Store) Tokens(ctx context.Context) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.label, t.created_at, t.expires_at, t.used_at, t.revoked_at, coalesce(t.run_id, ''), coalesce(r.state, '')
		FROM tokens t LEFT JOIN runs r ON r.id = t.run_id ORDER BY t.created_at, t.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Token
	for rows.Next() {
		var t Token
		var created, expires, used, revoked sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Label, &created, &expires, &used, &revoked, &t.RunID, &t.RunState); err != nil {
			return nil, err
		}
		t.CreatedAt, t.ExpiresAt, t.UsedAt, t.RevokedAt = at(created), at(expires), at(used), at(revoked)
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeToken stops a token and ends its sessions. A run that has started goes
// on; the admin can cancel it separately.
func (s *Store) RevokeToken(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := oneOf(tx, ErrNotFound, `UPDATE tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, s.nowMS(), id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM sessions WHERE token_id = ?`, id)
		return err
	})
}

// ReplaceToken gives a token a new secret, for somebody who lost theirs. The
// person and the run stay the same; the old token and its sessions stop.
func (s *Store) ReplaceToken(ctx context.Context, id string) (Token, string, error) {
	now := s.Now()
	secret := newToken()
	t := Token{ID: id, CreatedAt: now, ExpiresAt: now.Add(tokenLife)}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := oneOf(tx, ErrNotFound, `UPDATE tokens SET hash = ?, created_at = ?, expires_at = ? WHERE id = ? AND revoked_at IS NULL`,
			s.hash("token", normalToken(secret)), now.UnixMilli(), t.ExpiresAt.UnixMilli(), id); err != nil {
			return err
		}
		var used sql.NullInt64
		if err := tx.QueryRow(`SELECT label, used_at FROM tokens WHERE id = ?`, id).Scan(&t.Label, &used); err != nil {
			return err
		}
		t.UsedAt = at(used)
		_, err := tx.Exec(`DELETE FROM sessions WHERE token_id = ?`, id)
		return err
	})
	return t, secret, err
}

// Login starts a session for a token. The first login creates the person's
// run, which the token belongs to from then on. dryRun is fixed for the run at
// that moment: what was confirmed without real emails must never turn into
// real requests.
func (s *Store) Login(ctx context.Context, token string, dryRun bool) (session string, err error) {
	now := s.nowMS()
	session = rand.Text() + rand.Text()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var id string
		var expires int64
		var run, state sql.NullString
		err := tx.QueryRow(`SELECT t.id, t.expires_at, t.run_id, r.state FROM tokens t LEFT JOIN runs r ON r.id = t.run_id
			WHERE t.hash = ? AND t.revoked_at IS NULL`, s.hash("token", normalToken(token))).Scan(&id, &expires, &run, &state)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrToken
		case err != nil:
			return err
		case !run.Valid && now >= expires, state.String == string(StateDeleted):
			return ErrToken
		}
		if !run.Valid {
			runID := shortID(10)
			if _, err := tx.Exec(`INSERT INTO runs (id, tag, state, dry_run, created_at, active_at) VALUES (?, ?, 'draft', ?, ?, ?)`,
				runID, shortID(8), dryRun, now, now); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE tokens SET used_at = ?, run_id = ? WHERE id = ?`, now, runID, id); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`INSERT INTO sessions (hash, token_id, expires_at) VALUES (?, ?, ?)`,
			s.hash("session", session), id, s.Now().Add(sessionLife).UnixMilli())
		return err
	})
	if err != nil {
		return "", err
	}
	return session, nil
}

// Session returns the run a session belongs to.
func (s *Store) Session(ctx context.Context, session string) (*Run, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT t.run_id FROM sessions s JOIN tokens t ON t.id = s.token_id
		WHERE s.hash = ? AND s.expires_at > ? AND t.revoked_at IS NULL AND t.run_id IS NOT NULL`,
		s.hash("session", session), s.nowMS()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.Run(ctx, id)
}

// Logout ends a session.
func (s *Store) Logout(ctx context.Context, session string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash = ?`, s.hash("session", session))
	return err
}

func oneOf(tx *sql.Tx, otherwise error, query string, args ...any) error {
	res, err := tx.Exec(query, args...)
	return one(res, err, otherwise)
}
