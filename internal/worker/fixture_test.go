package worker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

const day = 24 * time.Hour

// The real Delistd doesn't know about the clock of these tests. For it, a week
// of sending happens within seconds.
func init() { limitMargin = 100_000 }

var realMargin = limitMargin

var errSpam = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "This message was blocked because its content presents a potential security issue."}

// fixture is a complete Expunge without the web pages: the real Delistd, a
// fake Gmail account and a clock that jumps to whenever something is due.
type fixture struct {
	*testing.T
	w     *Worker
	g     *testmail.Gmail
	cfg   *config.Config
	list  string
	clock time.Time
	start time.Time

	sent    []sent // broker emails in the order they were accepted
	seen    int
	answers map[string]func(e testmail.Email) // by broker address
	brokers map[string]brokers.Broker         // by address
}

type sent struct {
	run, broker string
	us          bool
	at          time.Time
	email       testmail.Email
}

// brokerFile makes a list of n European companies and us American ones.
func brokerFile(t *testing.T, dir string, n, us int) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("brokers:\n")
	add := func(id, region string) {
		fmt.Fprintf(&b, "  - {id: %s, name: %s Data, email: privacy@%s.example, website: \"https://www.%s.example\", opt_out_url: \"https://www.%s.example/opt-out\", region: %s, category: marketing}\n",
			id, strings.ToUpper(id), id, id, id, region)
	}
	for i := range n {
		add(fmt.Sprintf("eu%02d", i), "eu")
	}
	for i := range us {
		add(fmt.Sprintf("us%02d", i), "us")
	}
	path := filepath.Join(dir, "list.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testConfig(g *testmail.Gmail, dir string) *config.Config {
	base, _ := url.Parse("https://expunge.example.com/")
	return &config.Config{
		BaseURL: base, Secret: []byte("0123456789abcdef0123456789abcdef"), OperatorName: "Olivia Operator", AdminEmail: "admin@operator.example",
		Mail:       config.Mail{Address: g.Address, Password: g.Password, SMTPHost: g.Host, SMTPPort: g.SMTPPort, IMAPHost: g.Host, IMAPPort: g.IMAPPort, AuthServerID: "mx.google.com"},
		BrokerList: "full", BrokerRegions: []string{"eu"}, OfferUS: true, ExcludedCategories: []string{"financial-b2b", "requires-id"},
		DailyPerUser: 200, DailyTotal: 400, MaxActive: 2, ReplyWait: 45 * day, DeleteAfter: 30 * day, DataDir: dir,
	}
}

func newWorker(cfg *config.Config, s *store.Store, list *brokers.List, conf *tls.Config, bin string, log *slog.Logger) *Worker {
	w := New(cfg, s, list, log)
	w.Delistd.Path, w.Mailbox.TLS, w.SMTP.TLS = bin, conf, conf
	return w
}

func setup(t *testing.T, european, american int, change func(*config.Config)) *fixture {
	t.Helper()
	t.Parallel()
	bin := testmail.Delistd(t)
	g := testmail.New(t)
	dir := t.TempDir()
	// A little ahead of the real clock, which Delistd uses: it takes an answer
	// that seems older than the request for one to an earlier request.
	clock := time.Now().Truncate(time.Second).Add(time.Hour)
	f := &fixture{T: t, g: g, cfg: testConfig(g, dir), clock: clock, answers: map[string]func(testmail.Email){}, brokers: map[string]brokers.Broker{}}
	f.start = f.clock
	if change != nil {
		change(f.cfg)
	}
	g.SetTime(f.clock)
	if err := os.MkdirAll(f.cfg.DelistdHome(), 0o700); err != nil {
		t.Fatal(err)
	}
	f.list = brokerFile(t, t.TempDir(), european, american)
	f.restart(bin)
	for _, b := range f.w.Brokers.All() {
		f.brokers[b.Email] = b
	}
	return f
}

// restart replaces the program, as after an update or a crash. Everything it
// knew without writing it down is gone.
func (f *fixture) restart(bin ...string) {
	f.Helper()
	path := ""
	if f.w != nil {
		path = f.w.Delistd.Path
		if err := f.w.Store.Close(); err != nil {
			f.Fatal(err)
		}
	} else {
		path = bin[0]
	}
	s, err := store.Open(f.cfg.Database(), f.cfg.Secret)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })
	s.Now = func() time.Time { return f.clock }
	list, err := brokers.ReadFile(f.list)
	if err != nil {
		f.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(testLog{f}, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	f.w = newWorker(f.cfg, s, list, &tls.Config{RootCAs: f.g.RootCAs}, path, log)
}

// testLog shows the log of a failed test, and makes sure that nothing personal
// ever gets into it.
type testLog struct{ f *fixture }

func (l testLog) Write(p []byte) (int, error) {
	for _, private := range []string{"private.example", "Test-Surname", "Secret Street", l.f.g.Password} {
		if strings.Contains(string(p), private) {
			l.f.Errorf("the log contains %q: %s", private, p)
		}
	}
	l.f.Logf("%s  %s", l.f.clock.Sub(l.f.start).Round(time.Second), strings.TrimSpace(string(p)))
	return len(p), nil
}

func (f *fixture) ok(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) details(name string) person.Details {
	return person.Details{FirstName: name, LastName: "Test-Surname", Country: "DE", Email: strings.ToLower(name) + "@private.example",
		OtherEmails: []string{"old-" + strings.ToLower(name) + "@private.example"}, Street: "Secret Street 1", City: "Berlin"}
}

func compose(secret *string) store.Compose {
	return func(_ *store.Run, s string) store.Message {
		*secret = s
		return store.Message{Subject: "Please confirm", Text: "Link", HTML: "Link"}
	}
}

// form fills in the form for somebody and returns the run.
func (f *fixture) form(name string, us bool) string {
	f.Helper()
	ctx, s := f.Context(), f.w.Store
	token, err := s.CreateToken(ctx, name)
	f.ok(err)
	session, err := s.Login(ctx, token.Link)
	f.ok(err)
	f.ok(s.SaveDetails(ctx, token.ID, f.details(name), f.cfg.DryRun))
	r, err := s.Session(ctx, session)
	f.ok(err)
	f.ok(s.ChooseUS(ctx, r.ID, us))
	return r.ID
}

// sign does everything but the confirmation, and returns the secret of the
// link for that.
func (f *fixture) sign(id string) (secret string) {
	f.Helper()
	r := f.run(id)
	f.ok(f.w.Store.Sign(f.Context(), id, r.Details.FullName(), "I authorize.", r.US, f.cfg.DryRun, compose(&secret)))
	return secret
}

// person takes somebody through every step up to the queue.
func (f *fixture) person(name string, us bool) string {
	f.Helper()
	id := f.form(name, us)
	_, err := f.w.Store.ConfirmEmail(f.Context(), f.sign(id))
	f.ok(err)
	return id
}

func (f *fixture) run(id string) *store.Run {
	f.Helper()
	r, err := f.w.Store.Run(context.WithoutCancel(f.Context()), id)
	f.ok(err)
	return r
}

func (f *fixture) state(id string) store.State { f.Helper(); return f.run(id).State }

// step does what is due now, lets the brokers answer, and moves the clock to
// the next appointment.
func (f *fixture) step() {
	f.Helper()
	f.g.SetTime(f.clock) // a test may have moved it
	next := f.w.Step(f.Context())
	f.mail()
	f.collect()
	if f.clock.Before(next) {
		f.clock = next
	} else {
		f.clock = f.clock.Add(50 * time.Millisecond)
	}
	f.g.SetTime(f.clock)
}

// mail sends Expunge's own emails.
func (f *fixture) mail() {
	for {
		_, err := f.w.Store.DueMail(f.Context())
		if errors.Is(err, store.ErrNotFound) {
			return
		}
		f.ok(err)
		f.w.SendMail(f.Context())
		if f.cfg.DryRun {
			return // it stays in the outbox
		}
	}
}

func (f *fixture) collect() {
	f.Helper()
	all := f.g.Emails()
	for _, e := range all[f.seen:] {
		b, toBroker := f.brokers[e.To]
		if !toBroker {
			continue
		}
		run := ""
		for _, r := range f.runs() {
			if strings.Contains(e.Subject, "[XP-"+strings.ToUpper(r.Tag)+"]") {
				run = r.ID
			}
		}
		if run == "" {
			f.Errorf("nobody's email: %s to %s", e.Subject, e.To)
		}
		f.sent = append(f.sent, sent{run: run, broker: b.ID, us: b.US(), at: f.clock, email: e})
		if answer := f.answers[e.To]; answer != nil {
			answer(e)
		}
	}
	f.seen = len(all)
}

func (f *fixture) runs() []*store.Run {
	f.Helper()
	runs, err := f.w.Store.Runs(f.Context(), store.StateDraft, store.StateQueued, store.StateSending, store.StateWaiting, store.StateComplete, store.StateCancelled, store.StateDeleted)
	f.ok(err)
	return runs
}

// until steps until done says so.
func (f *fixture) until(what string, limit time.Duration, done func() bool) {
	f.Helper()
	end := f.clock.Add(limit)
	for !done() {
		if f.clock.After(end) {
			f.Fatalf("after %v: still not %s", limit, what)
		}
		f.step()
	}
}

// pass lets time go by.
func (f *fixture) pass(d time.Duration) {
	f.Helper()
	end := f.clock.Add(d)
	f.until("later", d+2*time.Hour, func() bool { return !f.clock.Before(end) })
}

// skip moves the clock without doing anything in between, as if the program
// had been off.
func (f *fixture) skip(d time.Duration) { f.Helper(); f.clock = f.clock.Add(d); f.step() }

// to returns the brokers a run has contacted, with the number of emails each.
func (f *fixture) to(run string) map[string]int {
	out := map[string]int{}
	for _, s := range f.sent {
		if s.run == run {
			out[s.broker]++
		}
	}
	return out
}

func (f *fixture) noDuplicates() {
	f.Helper()
	seen := map[string]int{}
	for _, s := range f.sent {
		seen[s.run+" "+s.broker]++
	}
	for k, n := range seen {
		if n > 1 {
			f.Errorf("%s got %d emails", k, n)
		}
	}
}

// userMail returns the emails Expunge wrote to somebody, by subject.
func (f *fixture) userMail(name string) map[string]testmail.Email {
	out := map[string]testmail.Email{}
	for _, e := range f.g.To(strings.ToLower(name) + "@private.example") {
		out[e.Subject] = e
	}
	return out
}

func (f *fixture) adminMail() []testmail.Email { return f.g.To(f.cfg.AdminEmail) }

// traces looks for text in the data directory and in the mail account.
func (f *fixture) traces(texts ...string) []string {
	f.Helper()
	var found []string
	contains := func(b []byte) string {
		low := strings.ToLower(string(b))
		for _, t := range texts {
			if strings.Contains(low, strings.ToLower(t)) {
				return t
			}
		}
		return ""
	}
	f.ok(filepath.WalkDir(f.cfg.DataDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if t := contains(b); t != "" {
			found = append(found, fmt.Sprintf("%q in %s", t, strings.TrimPrefix(path, f.cfg.DataDir)))
		}
		return err
	}))
	for _, raw := range f.g.Everything() {
		if t := contains(raw); t != "" {
			found = append(found, fmt.Sprintf("%q in a message", t))
		}
	}
	return found
}
