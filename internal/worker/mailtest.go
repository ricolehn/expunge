package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/mailbox"
	"github.com/ricolehn/expunge/internal/store"
)

// MailTest is what the admin learns from testing the mail account: whether
// both logins work, and whether every kind of email arrives.
type MailTest struct {
	Began time.Time  `json:"began"`
	Ended time.Time  `json:"ended"`
	To    string     `json:"to"`
	Steps []MailStep `json:"steps"`
}

// MailStep is one part of the test.
type MailStep struct {
	Name  string `json:"name"`
	Done  bool   `json:"done"`
	Error string `json:"error,omitempty"` // why it didn't work
}

const (
	metaMailTest = "mail_test"
	mailTestLife = 5 * time.Minute // after that, something interrupted it
)

// LastMailTest returns the newest test, or nil if there was none.
func LastMailTest(ctx context.Context, s *store.Store) (*MailTest, error) {
	v, err := s.Meta(ctx, metaMailTest)
	if err != nil || v == "" {
		return nil, err
	}
	var t MailTest
	return &t, json.Unmarshal([]byte(v), &t)
}

// Running reports whether the test is still going on.
func (t *MailTest) Running(now time.Time) bool {
	return t != nil && t.Ended.IsZero() && now.Sub(t.Began) < mailTestLife
}

// Passed reports whether everything worked.
func (t *MailTest) Passed() bool {
	if t == nil || t.Ended.IsZero() {
		return false
	}
	for _, s := range t.Steps {
		if !s.Done || s.Error != "" {
			return false
		}
	}
	return true
}

func (w *Worker) saveMailTest(ctx context.Context, t *MailTest) error {
	doc, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return w.Store.SetMeta(ctx, metaMailTest, string(doc))
}

// StartMailTest sends every kind of email once to the admin, in the
// background. It does nothing if a test is going on.
func (w *Worker) StartMailTest(ctx context.Context) error {
	w.init()
	last, err := LastMailTest(ctx, w.Store)
	if err != nil || last.Running(w.now()) {
		return err
	}
	t := &MailTest{Began: w.now(), To: w.Config.AdminEmail, Steps: []MailStep{{Name: "Log in to send emails"}, {Name: "Log in to read the answers"}}}
	for _, e := range w.examples() {
		t.Steps = append(t.Steps, MailStep{Name: "Send: " + e.Name})
	}
	if err := w.saveMailTest(ctx, t); err != nil {
		return err
	}
	select {
	case w.wakeTest <- struct{}{}:
	default:
	}
	return nil
}

func (w *Worker) examples() []mail.Example {
	return mail.NewWriter(time.Time{}, w.Config, w.now()).Examples()
}

// testMail does the test that StartMailTest has prepared.
func (w *Worker) testMail(ctx context.Context) {
	t, err := LastMailTest(ctx, w.Store)
	if err != nil || !t.Running(w.now()) {
		return
	}
	done := func(i int, err error) {
		t.Steps[i].Done = err == nil
		if err != nil {
			t.Steps[i].Error = err.Error()
			w.Log.Warn("the test of the mail account found a problem", "step", t.Steps[i].Name, "error", err)
		}
		if err := w.saveMailTest(ctx, t); err != nil {
			w.Log.Error("can't store the test of the mail account", "error", err)
		}
	}
	x, err := w.SMTP.Open(ctx)
	done(0, w.explain(err, w.Config.Mail.SMTPHost, w.Config.Mail.SMTPPort))
	done(1, w.CheckMailbox(ctx))
	if x != nil {
		for i, e := range w.examples() {
			err := x.Send(store.Mail{ID: int64(i + 1), Kind: store.KindAdmin, To: t.To, CreatedAt: w.now(), Message: e.Message})
			if errors.Is(err, mail.ErrRefused) {
				err = fmt.Errorf("%w. Is the address in EXPUNGE_ADMIN_EMAIL right?", err)
			}
			if done(i+2, err); err != nil {
				break // the others wouldn't fare any better
			}
		}
		_ = x.Close()
	}
	if ctx.Err() != nil {
		return
	}
	t.Ended = w.now()
	if err := w.saveMailTest(ctx, t); err != nil {
		w.Log.Error("can't store the test of the mail account", "error", err)
	}
	w.Log.Info("the mail account was tested", "passed", t.Passed())
}

// CheckSending tests the login for sending.
func (w *Worker) CheckSending(ctx context.Context) error {
	return w.explain(w.SMTP.Check(ctx), w.Config.Mail.SMTPHost, w.Config.Mail.SMTPPort)
}

// CheckMailbox tests the login for reading, and whether Expunge can delete
// emails for good.
func (w *Worker) CheckMailbox(ctx context.Context) error {
	box, err := w.Mailbox.Check(ctx)
	if err == nil && box.Trash == "" {
		return errors.New("the login works, but the trash isn't visible over IMAP, so Expunge couldn't delete emails for good. In Gmail, open Settings, Labels and tick “Show in IMAP” for Trash")
	}
	return w.explain(err, w.Config.Mail.IMAPHost, w.Config.Mail.IMAPPort)
}

// explain says what to do about a login that doesn't work.
func (w *Worker) explain(err error, host string, port int) error {
	switch {
	case err == nil:
		return nil
	case w.Config.Mail.Password == "":
		return errors.New("EXPUNGE_GMAIL_APP_PASSWORD isn't set")
	case errors.Is(err, mail.ErrLogin), errors.Is(err, mailbox.ErrLogin):
		if strings.HasSuffix(host, "gmail.com") {
			return fmt.Errorf("%w. Check EXPUNGE_GMAIL_ADDRESS, and use an app password in EXPUNGE_GMAIL_APP_PASSWORD, not the password of the account", err)
		}
		return fmt.Errorf("%w. Check the address and the password", err)
	}
	return fmt.Errorf("%s on port %d doesn't answer as it should: %w", host, port, err)
}
