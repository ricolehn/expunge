package worker

import (
	"crypto/tls"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/client"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

func (f *fixture) paused() (bool, string) {
	f.Helper()
	until, why, err := Paused(f.Context(), f.w.Store)
	f.ok(err)
	return !until.IsZero(), why
}

// states counts the requests of a run by state.
func (f *fixture) states(id string) map[store.RequestState]int {
	f.Helper()
	requests, err := f.w.Store.Requests(f.Context(), id)
	f.ok(err)
	out := map[store.RequestState]int{}
	for _, q := range requests {
		out[q.State]++
	}
	return out
}

func (f *fixture) wantStates(id string, want map[store.RequestState]int) {
	f.Helper()
	if got := f.states(id); !maps.Equal(got, want) {
		f.Errorf("requests %v, want %v", got, want)
	}
}

// Gmail refuses more emails: sending stops for 24 hours, the admin hears about
// it, and everything goes on where it stopped.
func TestGmailLimit(t *testing.T) {
	for name, refuse := range map[string]func(g *testmail.Gmail, on bool){
		"at the recipient": func(g *testmail.Gmail, on bool) {
			g.Refuse(map[bool]func(string, string) error{true: func(_, _ string) error { return testmail.ErrLimit }}[on])
		},
		"after the letter": func(g *testmail.Gmail, on bool) {
			g.AfterData(map[bool]func(testmail.Email) error{true: func(testmail.Email) error { return testmail.ErrLimit }}[on])
		},
		"at the login": func(g *testmail.Gmail, on bool) { g.RefuseLogin(on) },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 8, 0, nil)
			id := f.person("Alice", false)
			f.until("three sent", day, func() bool { return len(f.sent) == 3 })
			refuse(f.g, true)
			f.until("paused", time.Hour, func() bool { on, _ := f.paused(); return on })
			began := f.clock
			if len(f.adminMail()) != 0 {
				t.Error("an email got out although everything is refused")
			}
			refuse(f.g, false)
			f.pass(20 * time.Hour)
			if on, why := f.paused(); !on || len(f.sent) != 3 {
				t.Errorf("paused: %v (%s), %d emails after 20 hours, want 3", on, why, len(f.sent))
			}
			if m := f.adminMail(); len(m) != 1 || !strings.Contains(m[0].Subject, "sending is paused") {
				t.Errorf("%d emails to the admin", len(m))
			}
			f.until("sent", 2*day, func() bool { return f.state(id) == store.StateWaiting })
			if gap := f.sent[3].at.Sub(began); gap < 23*time.Hour || gap > 25*time.Hour {
				t.Errorf("went on after %v, want about 24 hours", gap)
			}
			f.noDuplicates()
			f.wantStates(id, map[store.RequestState]int{store.RequestSent: 8})
		})
	}
}

// The admin has fixed the cause and doesn't want to wait.
func TestResume(t *testing.T) {
	f := setup(t, 8, 0, nil)
	id := f.person("Alice", false)
	f.g.RefuseLogin(true)
	f.ok(os.MkdirAll(f.cfg.RunDir(id), 0o700))
	// The mailbox can't be opened either, so not even the first email is tried.
	f.pass(35 * time.Minute)
	if len(f.sent) != 0 || f.state(id) != store.StateSending {
		t.Fatalf("%d emails, state %s", len(f.sent), f.state(id))
	}
	f.g.RefuseLogin(false)
	f.until("two sent", time.Hour, func() bool { return len(f.sent) == 2 })
	f.g.RefuseLogin(true)
	f.until("paused", time.Hour, func() bool { on, _ := f.paused(); return on })
	f.g.RefuseLogin(false)
	f.ok(Resume(t.Context(), f.w.Store))
	f.until("sent", 3*time.Hour, func() bool { return f.state(id) == store.StateWaiting })
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 8})
}

// The connection is gone: nothing is lost and nothing counts as an attempt.
func TestOffline(t *testing.T) {
	f := setup(t, 6, 0, nil)
	id := f.person("Alice", false)
	f.until("two sent", day, func() bool { return len(f.sent) == 2 })
	port := f.cfg.Mail.SMTPPort
	f.cfg.Mail.SMTPPort = 1 // nobody listens there
	f.restart()
	f.pass(5 * time.Hour)
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 2, store.RequestPlanned: 4})
	if on, why := f.paused(); on {
		t.Errorf("paused: %s", why)
	}
	f.cfg.Mail.SMTPPort = port
	f.restart()
	f.until("sent", 3*time.Hour, func() bool { return f.state(id) == store.StateWaiting })
	f.noDuplicates()
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 6})
	if m := f.adminMail(); len(m) != 1 || !strings.Contains(m[0].Subject, "can't be reached") {
		t.Errorf("%d emails to the admin", len(m))
	}
}

// One address doesn't exist, one company's letter is refused as spam, one
// connection breaks at the worst moment. The others aren't affected.
func TestSingleRefusals(t *testing.T) {
	f := setup(t, 9, 0, nil)
	tries := 0
	f.g.Refuse(func(_, to string) error {
		if to == "privacy@eu01.example" {
			return testmail.ErrNoUser
		}
		return nil
	})
	f.g.AfterData(func(e testmail.Email) error {
		if e.To == "privacy@eu02.example" {
			tries++
			return errSpam
		}
		return nil
	})
	f.g.HangUp(func(e testmail.Email) bool { return e.To == "privacy@eu03.example" })
	id := f.person("Alice", false)
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	f.noDuplicates()
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 6, store.RequestFailed: 2, store.RequestUnconfirmed: 1})
	if tries != maxTries {
		t.Errorf("the refused letter was tried %d times, want %d", tries, maxTries)
	}
	if n := f.to(id)["eu03"]; n != 1 {
		t.Errorf("%d emails to the company whose connection broke", n)
	}
	for _, m := range f.adminMail() {
		t.Errorf("the admin was told about it:\n%s", m.Text)
	}
	f.pass(2 * time.Hour)
	f.skip(45 * day)
	f.until("complete", day, func() bool { return f.state(id) == store.StateComplete })
	m := f.userMail("Alice")["Your Expunge run is complete"].Text
	for _, want := range []string{"\nBrokers contacted:                 9\n", "\nNot delivered:                     2\n", "\nStill open or unclear:             1\n", "\nNo response:                       6\n"} {
		if !strings.Contains(m, want) {
			t.Errorf("%q is missing", strings.TrimSpace(want))
		}
	}
}

// Many refusals are normal if others go through in between.
func TestScatteredRefusals(t *testing.T) {
	f := setup(t, 2*maxFailures+4, 0, nil)
	n := 0
	f.g.Refuse(func(_, to string) error {
		if !strings.HasPrefix(to, "privacy@") {
			return nil
		}
		if n++; n%2 == 0 {
			return testmail.ErrNoUser
		}
		return nil
	})
	id := f.person("Alice", false)
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: maxFailures + 2, store.RequestFailed: maxFailures + 2})
	for _, m := range f.adminMail() {
		t.Errorf("the admin was told about it:\n%s", m.Text)
	}
}

// Every letter is refused: that's not about the companies any more.
func TestEverythingRefused(t *testing.T) {
	f := setup(t, 20, 0, nil)
	tries := 0
	f.g.AfterData(func(e testmail.Email) error {
		if !strings.HasPrefix(e.To, "privacy@") {
			return nil
		}
		tries++
		return errSpam
	})
	id := f.person("Alice", false)
	f.pass(20 * time.Hour)
	if on, _ := f.paused(); !on || tries != maxFailures {
		t.Errorf("paused: %v after %d refused letters, want a pause after %d", on, tries, maxFailures)
	}
	if m := f.adminMail(); len(m) != 1 {
		t.Errorf("%d emails to the admin", len(m))
	}
	f.g.AfterData(nil)
	f.until("sent", 3*day, func() bool { return f.state(id) == store.StateWaiting })
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 20})
}

// Replies can't be read for a while: sending goes on, and no summary is made
// from old results.
func TestMailboxUnreachable(t *testing.T) {
	f := setup(t, 6, 0, nil)
	f.script()
	id := f.person("Alice", false)
	f.until("one sent", day, func() bool { return len(f.sent) == 1 })
	f.g.IMAPDown(true)
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	f.skip(45 * day)
	f.pass(5 * time.Hour)
	if f.state(id) != store.StateWaiting {
		t.Fatalf("the run is %s although nobody has read the answers", f.state(id))
	}
	if m := f.adminMail(); len(m) != 1 || !strings.Contains(m[0].Text, "reading the answers") {
		t.Errorf("%d emails to the admin", len(m))
	}
	f.g.IMAPDown(false)
	f.until("complete", 2*time.Hour, func() bool { return f.state(id) == store.StateComplete })
	if m := f.userMail("Alice")["Your Expunge run is complete"].Text; !strings.Contains(m, "\nDeleted:                           1\n") {
		t.Errorf("the summary ignores the answers:\n%s", m)
	}
}

// Without a mailbox nothing can be removed from it, so the deletion is not
// done until it can be reached again.
func TestDeletionWaitsForTheMailbox(t *testing.T) {
	f := setup(t, 4, 0, nil)
	f.script()
	id := f.person("Alice", false)
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	f.pass(2 * time.Hour)
	f.g.IMAPDown(true)
	f.ok(f.w.Store.Delete(t.Context(), id))
	f.step()
	if _, err := os.Stat(f.cfg.RunDir(id)); !os.IsNotExist(err) {
		t.Error("the files are still there, but they don't need the mailbox")
	}
	if f.state(id) == store.StateDeleted {
		t.Error("the run says it's deleted, but the emails are still there")
	}
	if len(f.traces("alice")) == 0 {
		t.Fatal("nothing left to delete, so the test proves nothing")
	}
	f.pass(time.Hour)
	f.g.IMAPDown(false)
	f.until("deleted", time.Hour, func() bool { return f.state(id) == store.StateDeleted })
	if left := f.traces("alice", "Test-Surname"); len(left) > 0 {
		t.Errorf("still there: %v", left)
	}
}

// Somebody deletes everything at the moment when an email to them goes out.
// Its copy must not stay behind in the mailbox.
func TestDeletionDuringAnEmail(t *testing.T) {
	for name, prepare := range map[string]func(f *fixture) string{
		"the first one": func(f *fixture) string { id := f.form("Alice", false); f.sign(id); return id },
		"the summary": func(f *fixture) string {
			id := f.person("Alice", false)
			f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
			f.clock = f.clock.Add(45*day + time.Hour)
			f.w.Step(f.Context()) // writes the summary, but doesn't send it
			return id
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4, 0, nil)
			id := prepare(f)
			before := len(f.g.To("alice@private.example"))
			leaving, sent := make(chan struct{}), make(chan struct{})
			f.g.AfterData(func(testmail.Email) error {
				close(leaving)
				time.Sleep(300 * time.Millisecond)
				return nil
			})
			go func() { defer close(sent); f.w.SendMail(t.Context()) }()
			<-leaving
			f.ok(f.w.Store.Delete(t.Context(), id))
			f.w.Step(t.Context())
			<-sent
			if len(f.g.To("alice@private.example")) != before+1 || f.state(id) != store.StateDeleted {
				t.Fatalf("no email or no deletion (%s), so the test proves nothing", f.state(id))
			}
			if left := f.traces("alice", "Test-Surname"); len(left) > 0 {
				t.Errorf("still there: %v", left)
			}
		})
	}
}

// Somebody removed a person's label in Gmail. The next round makes a new one.
func TestLabelRemoved(t *testing.T) {
	f := setup(t, 3, 0, nil)
	f.script()
	id := f.person("Alice", false)
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	c, err := client.Dial(net.JoinHostPort(f.g.Host, strconv.Itoa(f.g.IMAPPort)))
	f.ok(err)
	defer func() { _ = c.Logout() }()
	f.ok(c.StartTLS(&tls.Config{RootCAs: f.g.RootCAs, ServerName: f.g.Host}))
	f.ok(c.Login(f.g.Address, f.g.Password))
	f.ok(c.Delete("Expunge/" + f.run(id).Tag))
	f.g.Reply(f.sent[0].email, testmail.Reply{From: f.sent[0].email.To, Quote: true, Body: "One more thing."})
	f.pass(3 * time.Hour)
	if !slices.Contains(f.g.Folders(), "Expunge/"+f.run(id).Tag) {
		t.Errorf("no folder for Alice: %v", f.g.Folders())
	}
	for job, e := range f.w.failures {
		t.Errorf("%s still fails: %d times", job, e.count)
	}
}

// The program is missing for a while.
func TestDelistdMissing(t *testing.T) {
	f := setup(t, 6, 0, nil)
	id := f.person("Alice", false)
	f.until("two sent", day, func() bool { return len(f.sent) == 2 })
	path := f.w.Delistd.Path
	f.w.Delistd.Path = filepath.Join(t.TempDir(), "missing")
	f.pass(2 * time.Hour)
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 2, store.RequestPlanned: 4})
	if m := f.adminMail(); len(m) != 1 || !strings.Contains(m[0].Text, "sending requests") {
		t.Errorf("%d emails to the admin", len(m))
	}
	f.w.Delistd.Path = path
	f.until("sent", 3*time.Hour, func() bool { return f.state(id) == store.StateWaiting })
	f.noDuplicates()
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 6})
}

// Confirmation links are opened, but only a clear answer counts as a deletion,
// and a link that doesn't work isn't opened for ever.
func TestConfirmationLinks(t *testing.T) {
	f := setup(t, 4, 0, nil)
	links := f.imitateLinks()
	links.accept("eu00")
	links.accept("eu01")
	ask := func(n int) func(testmail.Email) {
		return func(e testmail.Email) {
			f.g.Reply(e, testmail.Reply{From: e.To, Quote: true, Body: fmt.Sprintf("Hello,\n\nplease confirm your request by clicking this link: https://www.eu%02d.example/confirm?token=abc\n\nRegards", n)})
		}
	}
	for n := range 3 {
		f.answers[fmt.Sprintf("privacy@eu%02d.example", n)] = ask(n)
	}
	id := f.person("Alice", false)
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	f.pass(3 * day)
	want := map[string]int{"eu00": 1, "eu01": 1, "eu02": maxLinkTries}
	got := map[string]int{}
	for _, b := range links.opened() {
		got[b]++
	}
	if !maps.Equal(got, want) {
		t.Errorf("links opened: %v, want %v", got, want)
	}
	// One company answers after the confirmation, the other never does.
	i := slices.IndexFunc(f.sent, func(s sent) bool { return s.broker == "eu00" })
	f.g.Reply(f.sent[i].email, testmail.Reply{From: f.sent[i].email.To, Quote: true, Body: "Hello,\n\nwe have deleted all your personal data from our systems.\n\nRegards"})
	f.skip(45 * day)
	f.until("complete", day, func() bool { return f.state(id) == store.StateComplete })
	m := f.userMail("Alice")["Your Expunge run is complete"].Text
	for _, want := range []string{"\nDeleted:                           1\n", "\nStill open or unclear:             1\n", "\nSkipped, needed a manual step:     1\n", "\nNo response:                       1\n", "- EU02 Data: https://www.eu02.example/confirm?token=abc"} {
		if !strings.Contains(m, want) {
			t.Errorf("%q is missing", strings.TrimSpace(want))
		}
	}
	if t.Failed() {
		t.Log(m)
	}
}

// If every company has given a final answer, nobody has to wait 45 days.
func TestFinishesEarly(t *testing.T) {
	f := setup(t, 3, 0, nil)
	for i, body := range []string{"we have deleted all your personal data from our systems.", "we do not hold any personal data about you.", "please submit your request through our web form: https://www.eu02.example/privacy-request-form"} {
		f.answers[fmt.Sprintf("privacy@eu%02d.example", i)] = func(e testmail.Email) {
			f.g.Reply(e, testmail.Reply{From: e.To, Quote: true, Body: "Hello,\n\n" + body + "\n\nRegards"})
		}
	}
	id := f.person("Alice", false)
	f.until("complete", 3*time.Hour, func() bool { return f.state(id) == store.StateComplete })
}

// Cancelling stops the emails at once and frees the slot. The data stays until
// its deadline, or until the person deletes it.
func TestCancel(t *testing.T) {
	f := setup(t, 8, 0, func(c *config.Config) { c.MaxActive = 1 })
	alice, bob := f.person("Alice", false), f.person("Bob", false)
	f.until("three sent", day, func() bool { return len(f.to(alice)) == 3 })
	f.ok(f.w.Store.Cancel(t.Context(), alice))
	f.until("Bob sent", day, func() bool { return f.state(bob) == store.StateWaiting })
	if n := len(f.to(alice)); n != 3 {
		t.Errorf("%d emails for Alice, want the 3 from before", n)
	}
	if len(f.traces("alice")) == 0 {
		t.Error("cancelling already deleted everything")
	}
	f.skip(30*day + time.Hour)
	f.until("deleted", day, func() bool { return f.state(alice) == store.StateDeleted })
	if left := f.traces("alice"); len(left) > 0 {
		t.Errorf("still there: %v", left)
	}
}

// A dry run does everything except sending: nobody gets any email.
func TestDryRun(t *testing.T) {
	f := setup(t, 70, 5, func(c *config.Config) { c.DryRun, c.Mail.Password = true, "" })
	id := f.person("Alice", true)
	f.until("complete", time.Hour, func() bool { return f.state(id) == store.StateComplete })
	if n := f.g.Logins(); n != 0 {
		t.Fatalf("a dry run logged in to the mail account %d times", n)
	}
	f.wantStates(id, map[store.RequestState]int{store.RequestSent: 75})
	shown, err := f.w.Store.ShownMail(t.Context(), id)
	f.ok(err)
	var subjects []string
	for _, m := range shown {
		subjects = append(subjects, m.Subject)
	}
	if want := []string{"Your Expunge test run is complete", "Expunge has started", "Please confirm"}; !slices.Equal(subjects, want) {
		t.Errorf("emails to look at: %q, want %q", subjects, want)
	}
	if totals, _ := f.w.Store.AllTotals(t.Context()); totals.Runs != 0 {
		t.Errorf("a dry run counts in the totals: %+v", totals)
	}
	// The person sees what a real result looks like, but it isn't stored.
	if !strings.Contains(shown[0].Text, "of 75 companies say your data is gone") || strings.Contains(shown[0].Text, "\n0 of 75") {
		t.Errorf("no example of a result:\n%.600s", shown[0].Text)
	}
	requests, err := f.w.Store.Requests(t.Context(), id)
	f.ok(err)
	for _, q := range requests {
		if q.Result != "" {
			t.Fatalf("a made-up answer is stored: %+v", q)
		}
	}
	f.skip(30*day + time.Hour)
	f.until("deleted", time.Hour, func() bool { return f.state(id) == store.StateDeleted })
	if left := f.traces("alice", "Test-Surname"); len(left) > 0 {
		t.Errorf("still there: %v", left)
	}
}

// The admin switches a running site back to dry run: real runs stand still and
// go on later.
func TestBackToDryRun(t *testing.T) {
	f := setup(t, 6, 0, nil)
	alice := f.person("Alice", false)
	f.until("two sent", day, func() bool { return len(f.sent) == 2 })
	carol := f.form("Carol", false)
	f.sign(carol) // her confirmation email hasn't gone out yet
	f.cfg.DryRun = true
	f.restart()
	bob := f.person("Bob", false)
	f.until("Bob's dry run complete", 3*time.Hour, func() bool { return f.state(bob) == store.StateComplete })
	f.pass(day)
	if n := len(f.g.Emails()); n != 3 { // the started email and two requests
		t.Errorf("%d emails", n)
	}
	f.cfg.DryRun = false
	f.restart()
	f.until("Alice sent", day, func() bool { return f.state(alice) == store.StateWaiting })
	f.noDuplicates()
	f.wantStates(alice, map[store.RequestState]int{store.RequestSent: 6})
	if len(f.userMail("Carol")) != 1 || f.run(carol).DryRun {
		t.Error("Carol's email got lost")
	}
	if len(f.to(bob)) != 0 {
		t.Errorf("a dry run sent %d emails", len(f.to(bob)))
	}
}

// Delistd's own limit must stay above ours, or its silence would look like an
// email with an unknown fate.
func TestDelistdsOwnLimit(t *testing.T) {
	f := setup(t, 2, 0, nil)
	id := f.person("Alice", false)
	f.step()
	conf, err := os.ReadFile(filepath.Join(f.cfg.RunDir(id), "config.yaml"))
	f.ok(err)
	if want := fmt.Sprintf("daily_send_limit: %d\n", f.cfg.DailyPerUser+limitMargin); !strings.Contains(string(conf), want) {
		t.Errorf("no %q in Delistd's settings", want)
	}
	if realMargin < 2*batchSize {
		t.Errorf("a margin of %d is too small", realMargin)
	}
}
