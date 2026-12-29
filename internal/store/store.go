// Package store keeps Expunge's own data in SQLite: personal links, runs, the
// queue, what was sent to whom, results and outgoing emails to users.
package store

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite" // the database driver
)

//go:embed schema.sql
var schema string

//go:embed upgrade2.sql
var upgrade2 string

// schemaVersion goes up with every change to the schema; see migrate.
const schemaVersion = 2

// Errors callers can act on.
var (
	// ErrToken covers every reason a link doesn't work, so that nobody can
	// find out which one it is.
	ErrToken = errors.New("this link is unknown or was replaced")
	// ErrState means the run has moved on and the action no longer fits.
	ErrState = errors.New("this is not possible any more")
	// ErrNotFound means there is no such row.
	ErrNotFound = errors.New("not found")
	// ErrEmailBusy means another run for the same address is under way.
	ErrEmailBusy = errors.New("there is already a run for this email address")
)

// Store is the database.
type Store struct {
	db     *sql.DB
	secret []byte
	// Now is the clock. Tests replace it.
	Now func() time.Time

	password sync.Mutex // held while a password is checked, which is slow on purpose
}

// Open opens or creates the database.
func Open(path string, secret []byte) (*Store, error) {
	q := url.Values{"_txlock": {"immediate"}, "_pragma": {
		"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)",
		// overwrite deleted rows instead of leaving them in free pages
		"secure_delete(1)",
	}}
	db, err := sql.Open("sqlite", "file:"+url.PathEscape(path)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, secret: secret, Now: time.Now}
	if err := errors.Join(s.migrate(context.Background()), s.checkSecret(context.Background())); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
			return err
		}
		var err error
		switch v {
		case schemaVersion:
			return nil
		case 0:
			_, err = tx.Exec(schema)
		case 1:
			if _, err = tx.Exec(upgrade2, s.nowMS()); err == nil {
				err = s.deriveLinks(tx)
			}
		default:
			err = fmt.Errorf("it was written by a newer version of Expunge (schema %d, this one knows %d)", v, schemaVersion)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(`PRAGMA user_version = ` + strconv.Itoa(schemaVersion))
		return err
	})
}

// MetaNewSecret is set if EXPUNGE_SECRET has changed, until the admin has seen
// that everybody needs their link again.
const MetaNewSecret = "new_secret"

// checkSecret notices that EXPUNGE_SECRET has changed. Everything that was
// protected with the old one is useless then, so it is made again: personal
// links get new secrets, and the admin chooses a new password.
func (s *Store) checkSecret(ctx context.Context) error {
	const key = "secret_check"
	now := hex.EncodeToString(s.hash("check", ""))
	was, err := s.Meta(ctx, key)
	if err != nil || was == now {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := setMeta(tx, key, now); err != nil || was == "" {
			return err
		}
		for _, q := range []string{
			`UPDATE tokens SET old_hash = NULL`,
			`DELETE FROM sessions`,
			`DELETE FROM confirmations`,
			`DELETE FROM admin_sessions`,
			`DELETE FROM meta WHERE key = '` + metaPassword + `'`,
			`INSERT INTO meta (key, value) SELECT '` + MetaNewSecret + `', '1' WHERE EXISTS (SELECT 1 FROM tokens WHERE label <> '')
				ON CONFLICT (key) DO NOTHING`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return s.deriveLinks(tx)
	})
}

func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Scrub makes sure deleted rows don't stay readable in the write-ahead log.
func (s *Store) Scrub(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

func (s *Store) hash(purpose, value string) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(purpose + "\x00" + value))
	return m.Sum(nil)
}

// shortID is a random name for rows people have to type, without letters and
// digits that look alike.
func shortID(n int) string {
	const alphabet = "bcdfghjkmnpqrstvwxz23456789"
	out := make([]byte, 0, n)
	buf := make([]byte, 1)
	for len(out) < n {
		_, _ = rand.Read(buf)
		if int(buf[0]) < len(alphabet)*(256/len(alphabet)) {
			out = append(out, alphabet[int(buf[0])%len(alphabet)])
		}
	}
	return string(out)
}

func (s *Store) nowMS() int64 { return s.Now().UnixMilli() }

// at turns a column into a time; NULL is the zero time.
func at(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}

func msOrNull(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// one runs a statement that has to change exactly one row.
func one(res sql.Result, err error, otherwise error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return otherwise
}

func oneOf(tx *sql.Tx, otherwise error, query string, args ...any) error {
	res, err := tx.Exec(query, args...)
	return one(res, err, otherwise)
}

// ---- single values ----

type database interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

func meta(db database, key string) (string, error) {
	var v string
	err := db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func setMeta(db database, key, value string) error {
	if value == "" {
		_, err := db.Exec(`DELETE FROM meta WHERE key = ?`, key)
		return err
	}
	_, err := db.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Meta returns a stored value, or "" if there is none.
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return meta(s.db, key)
}

// SetMeta stores a value; "" removes it.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return setMeta(s.db, key, value)
}

// MetaTime reads a time stored with SetMetaTime.
func (s *Store) MetaTime(ctx context.Context, key string) (time.Time, error) {
	v, err := s.Meta(ctx, key)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	return time.UnixMilli(ms), err
}

// SetMetaTime stores a time; the zero time removes it.
func (s *Store) SetMetaTime(ctx context.Context, key string, t time.Time) error {
	if t.IsZero() {
		return s.SetMeta(ctx, key, "")
	}
	return s.SetMeta(ctx, key, strconv.FormatInt(t.UnixMilli(), 10))
}
