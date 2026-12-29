package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

// The admin tests the mail account, also before real emails are turned on.
func TestMailTest(t *testing.T) {
	f := setup(t, 2, 0, func(c *config.Config) { c.DryRun = true })
	ctx := t.Context()
	test := func() *MailTest {
		t.Helper()
		f.ok(f.w.StartMailTest(ctx))
		last, err := LastMailTest(ctx, f.w.Store)
		f.ok(err)
		if !last.Running(f.clock) || last.Passed() || len(last.Steps) != 8 {
			t.Fatalf("a test that has just begun: %+v", last)
		}
		began := last.Began
		f.clock = f.clock.Add(time.Second)
		f.ok(f.w.StartMailTest(ctx)) // an impatient second click
		if last, _ = LastMailTest(ctx, f.w.Store); !last.Began.Equal(began) {
			t.Error("a second test began")
		}
		f.w.testMail(ctx)
		last, err = LastMailTest(ctx, f.w.Store)
		f.ok(err)
		if last.Running(f.clock) {
			t.Error("the test never ends")
		}
		f.clock = f.clock.Add(time.Minute)
		return last
	}

	if last, err := LastMailTest(ctx, f.w.Store); last != nil || err != nil || last.Running(f.clock) || last.Passed() {
		t.Errorf("before the first test: %+v, %v", last, err)
	}
	if last := test(); !last.Passed() {
		t.Errorf("not passed: %+v", last)
	}
	got := f.adminMail()
	if len(got) != 6 || len(f.g.Emails()) != 6 {
		t.Fatalf("%d emails to the admin, %d in total, want 6", len(got), len(f.g.Emails()))
	}
	for _, e := range got {
		if !strings.HasPrefix(e.Subject, "Example ") {
			t.Errorf("not marked as an example: %q", e.Subject)
		}
	}

	f.g.RefuseLogin(true)
	last := test()
	if last.Passed() || !strings.Contains(last.Steps[0].Error, "refused the login") || !strings.Contains(last.Steps[1].Error, "refused the login") || last.Steps[2].Done || last.Steps[2].Error != "" {
		t.Errorf("with a wrong password: %+v", last)
	}
	f.g.RefuseLogin(false)
	f.g.Refuse(func(_, _ string) error { return testmail.ErrNoUser })
	last = test()
	if last.Passed() || !last.Steps[0].Done || !last.Steps[1].Done || !strings.Contains(last.Steps[2].Error, "EXPUNGE_ADMIN_EMAIL") || last.Steps[3].Done {
		t.Errorf("with a wrong admin address: %+v", last)
	}
	f.g.Refuse(nil)
	if last = test(); !last.Passed() || len(f.adminMail()) != 12 {
		t.Errorf("after everything is fixed: %+v", last)
	}

	// The program is stopped in the middle.
	f.ok(f.w.StartMailTest(ctx))
	f.clock = f.clock.Add(mailTestLife)
	if last, _ := LastMailTest(ctx, f.w.Store); last.Running(f.clock) || last.Passed() {
		t.Errorf("an interrupted test: %+v", last)
	}
	stop, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() { defer close(ended); f.w.Run(stop) }()
	f.ok(f.w.StartMailTest(ctx))
	for i := 0; len(f.adminMail()) < 18; i++ {
		if i > 500 {
			t.Fatal("a running program doesn't notice the test")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-ended
}

// Without a password, the test says so instead of trying.
func TestMailTestWithoutPassword(t *testing.T) {
	f := setup(t, 2, 0, func(c *config.Config) { c.DryRun, c.Mail.Password = true, "" })
	f.w.Mailbox.Password, f.w.SMTP.Password = "", ""
	for what, err := range map[string]error{"sending": f.w.CheckSending(t.Context()), "reading": f.w.CheckMailbox(t.Context())} {
		if err == nil || !strings.Contains(err.Error(), "EXPUNGE_GMAIL_APP_PASSWORD isn't set") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// The daily limit starts at 50 with the first request and rises every week.
func TestWarmUp(t *testing.T) {
	f := setup(t, 60, 0, func(c *config.Config) { c.DailyTotal = 0 })
	alice, bob := f.person("Alice", false), f.person("Bob", false)
	f.pass(23 * time.Hour)
	if n := len(f.sent); n != 50 {
		t.Errorf("%d emails on the first day, want 50", n)
	}
	first, err := f.w.Store.MetaTime(t.Context(), store.MetaFirstRequest)
	f.ok(err)
	if first.Before(f.start) || first.After(f.start.Add(time.Hour)) {
		t.Errorf("the first request was at %v", first)
	}
	f.until("sent", 5*day, func() bool { return f.state(alice) == store.StateWaiting && f.state(bob) == store.StateWaiting })
	f.skip(8 * day)
	n := len(f.sent)
	f.person("Carol", false)
	f.person("Dave", false)
	f.pass(23 * time.Hour)
	if n = len(f.sent) - n; n != 100 {
		t.Errorf("%d emails on a day in the second week, want 100", n)
	}
	f.noDuplicates()
}

// The dashboard says what doesn't work, and stops saying so.
func TestTrouble(t *testing.T) {
	f := setup(t, 3, 0, nil)
	f.person("Alice", false)
	f.g.RefuseLogin(true)
	f.step()
	what, err := Trouble(t.Context(), f.w.Store)
	f.ok(err)
	if len(what) == 0 || !strings.Contains(strings.Join(what, "\n"), "reading the answers: the mailbox refused the login") {
		t.Errorf("trouble: %q", what)
	}
	f.g.RefuseLogin(false)
	f.pass(2 * time.Hour)
	if what, _ := Trouble(t.Context(), f.w.Store); len(what) != 0 {
		t.Errorf("still in trouble: %q", what)
	}
	// a new program starts with a clean slate
	f.ok(f.w.Store.SetMeta(t.Context(), metaTrouble, "something old"))
	f.restart()
	f.step()
	if what, _ := Trouble(t.Context(), f.w.Store); len(what) != 0 {
		t.Errorf("old trouble: %q", what)
	}
}
