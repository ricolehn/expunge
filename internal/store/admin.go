package store

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"
)

const (
	metaPassword = "admin_password"
	metaSetup    = "admin_setup_until"

	// setupWindow is how long after a start the first password can be chosen.
	// Whoever comes first becomes the admin, so the door isn't open for ever.
	setupWindow = 30 * time.Minute

	adminLife = 30 * 24 * time.Hour
)

// AdminLife is how long the admin stays logged in.
const AdminLife = adminLife

// passwordRounds makes guessing slow for somebody who has the database.
// Tests lower it.
var passwordRounds = 600_000

// ErrPassword means that the password is wrong.
var ErrPassword = errors.New("the password is wrong")

// Admin says whether there is an admin password, and until when the first one
// can be chosen if there is none.
func (s *Store) Admin(ctx context.Context) (exists bool, setup time.Time, err error) {
	v, err := s.Meta(ctx, metaPassword)
	if err != nil || v != "" {
		return v != "", time.Time{}, err
	}
	setup, err = s.MetaTime(ctx, metaSetup)
	if err != nil || !s.Now().Before(setup) {
		return false, time.Time{}, err
	}
	return false, setup, nil
}

// OpenSetup lets the admin choose the first password for a while. It does
// nothing if there is one.
func (s *Store) OpenSetup(ctx context.Context) error {
	exists, _, err := s.Admin(ctx)
	if err != nil || exists {
		return err
	}
	return s.SetMetaTime(ctx, metaSetup, s.Now().Add(setupWindow))
}

// ResetAdmin forgets the password and lets the admin choose a new one.
func (s *Store) ResetAdmin(ctx context.Context) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM admin_sessions`); err != nil {
			return err
		}
		return setMeta(tx, metaPassword, "")
	})
	if err != nil {
		return err
	}
	return s.OpenSetup(ctx)
}

// CreateAdmin stores the first password and logs the admin in.
func (s *Store) CreateAdmin(ctx context.Context, password string) (session string, err error) {
	// The effort below is only for somebody who may do this at all.
	if exists, until, err := s.Admin(ctx); err != nil {
		return "", err
	} else if exists || until.IsZero() {
		return "", ErrState
	}
	stored := s.lockPassword(password)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		until, err := meta(tx, metaSetup)
		if err != nil {
			return err
		}
		// Between looking at the page and sending it, somebody else may have been
		// faster.
		if err := oneOf(tx, ErrState, `INSERT INTO meta (key, value) SELECT ?, ? WHERE CAST(? AS INTEGER) > ? AND NOT EXISTS (SELECT 1 FROM meta WHERE key = ?)`,
			metaPassword, stored, until, s.nowMS(), metaPassword); err != nil {
			return err
		}
		if err := setMeta(tx, metaSetup, ""); err != nil {
			return err
		}
		session, err = s.enterAdmin(tx)
		return err
	})
	return session, err
}

// LoginAdmin checks the password and starts a session.
func (s *Store) LoginAdmin(ctx context.Context, password string) (session string, err error) {
	checked, err := s.checkPassword(ctx, password)
	if err != nil {
		return "", err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if err := stillPassword(tx, checked); err != nil {
			return err
		}
		session, err = s.enterAdmin(tx)
		return err
	})
	return session, err
}

// CheckAdmin returns ErrPassword if a password isn't the admin's.
func (s *Store) CheckAdmin(ctx context.Context, password string) error {
	_, err := s.checkPassword(ctx, password)
	return err
}

// ChangeAdmin replaces the password. Every other browser is logged out.
func (s *Store) ChangeAdmin(ctx context.Context, old, password string) (session string, err error) {
	checked, err := s.checkPassword(ctx, old)
	if err != nil {
		return "", err
	}
	stored := s.lockPassword(password)
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if err := stillPassword(tx, checked); err != nil {
			return err
		}
		if err := setMeta(tx, metaPassword, stored); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM admin_sessions`); err != nil {
			return err
		}
		session, err = s.enterAdmin(tx)
		return err
	})
	return session, err
}

func (s *Store) enterAdmin(tx *sql.Tx) (string, error) {
	session := rand.Text() + rand.Text()
	_, err := tx.Exec(`INSERT INTO admin_sessions (hash, expires_at) VALUES (?, ?)`, s.hash("admin-session", session), s.Now().Add(adminLife).UnixMilli())
	return session, err
}

// AdminSession reports whether a session is the admin's.
func (s *Store) AdminSession(ctx context.Context, session string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM admin_sessions WHERE hash = ? AND expires_at > ?)`, s.hash("admin-session", session), s.nowMS()).Scan(&ok)
	return ok, err
}

// LogoutAdmin ends a session.
func (s *Store) LogoutAdmin(ctx context.Context, session string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE hash = ?`, s.hash("admin-session", session))
	return err
}

// lockPassword returns what is stored instead of a password. EXPUNGE_SECRET
// goes into it, so that the database alone isn't enough to try passwords.
func (s *Store) lockPassword(password string) string {
	s.password.Lock()
	defer s.password.Unlock()
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	return fmt.Sprintf("%d %s %s", passwordRounds, base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(s.stretch(password, salt, passwordRounds)))
}

func (s *Store) stretch(password string, salt []byte, rounds int) []byte {
	key, err := pbkdf2.Key(sha256.New, string(s.hash("admin-password", password)), salt, rounds, 32)
	if err != nil {
		panic(err) // only if the lengths above were wrong
	}
	return key
}

// checkPassword takes a moment. One check at a time, so that many guesses
// can't keep the server busy. It returns what the password was checked with,
// for stillPassword.
func (s *Store) checkPassword(ctx context.Context, password string) (stored string, err error) {
	s.password.Lock()
	defer s.password.Unlock()
	if stored, err = s.Meta(ctx, metaPassword); err != nil {
		return "", err
	}
	var rounds int
	var a, b string
	if _, err := fmt.Sscan(stored, &rounds, &a, &b); err != nil {
		return "", ErrPassword // there is none
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(a)
	want, err2 := base64.RawStdEncoding.DecodeString(b)
	if err := errors.Join(err1, err2); err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare(s.stretch(password, salt, rounds), want) != 1 {
		return "", ErrPassword
	}
	return stored, nil
}

// stillPassword refuses a password that was changed or reset while it was
// being checked. Otherwise the old one could undo that.
func stillPassword(tx *sql.Tx, checked string) error {
	stored, err := meta(tx, metaPassword)
	if err == nil && stored != checked {
		err = ErrPassword
	}
	return err
}
