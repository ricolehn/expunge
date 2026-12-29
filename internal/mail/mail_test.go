package mail

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

var day = time.Date(2027, 1, 11, 9, 0, 0, 0, time.UTC)

func setup(t *testing.T) (Writer, *testmail.Gmail, *Sender) {
	t.Helper()
	g := testmail.New(t)
	base, _ := url.Parse("https://expunge.example.com/")
	c := &config.Config{BaseURL: base, AdminEmail: "you@example.com", OperatorName: "Olivia Operator", DailyPerUser: 200, DailyTotal: 400, MaxActive: 2,
		ReplyWait: 45 * 24 * time.Hour, DeleteAfter: 30 * 24 * time.Hour}
	return Writer{Config: c}, g, &Sender{Host: g.Host, Port: g.SMTPPort, Login: g.Address, Password: g.Password, ReplyTo: c.AdminEmail, Domain: base.Host, TLS: testTLS(g)}
}

func run() *store.Run {
	return &store.Run{ID: "r", Tag: "k7m2q9tz", Details: person.Details{FirstName: "Zoë", LastName: "Müller", Country: "DE", Email: "zoe@private.example"},
		StartedAt: day, SentAt: day.Add(48 * time.Hour), FinishedAt: day.Add(47 * 24 * time.Hour)}
}

func TestSend(t *testing.T) {
	w, g, s := setup(t)
	m := store.Mail{ID: 7, Tag: "k7m2q9tz", Kind: store.KindStarted, To: "zoe@private.example", CreatedAt: day, Message: w.Started(run(), 231, 0, day)}
	if err := s.Send(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	got := g.To("zoe@private.example")
	if len(got) != 1 {
		t.Fatalf("%d emails", len(got))
	}
	e := got[0]
	if e.FromName != "Expunge" || e.From != g.Address || !strings.Contains(e.ReplyTo, "you@example.com") || e.Subject != "Expunge has started" {
		t.Errorf("from %q <%s>, reply to %q, subject %q", e.FromName, e.From, e.ReplyTo, e.Subject)
	}
	if !strings.HasPrefix(strings.Trim(e.MessageID, "<>"), "k7m2q9tz.7.") {
		t.Errorf("Message-ID %q doesn't start with the tag, so a deletion can't find it", e.MessageID)
	}
	if !strings.Contains(string(e.Raw), "\r\nX-Expunge-Ref: k7m2q9tz\r\n") {
		t.Error("the header with the tag is missing")
	}
	for _, version := range []string{e.Text, strings.NewReplacer("&#39;", "'", "&#34;", `"`).Replace(e.HTML)} {
		for _, want := range []string{"Hello Zoë,", "231 companies", why, whyLong, "27 February 2027", "US companies: no", "https://expunge.example.com/"} {
			if !strings.Contains(version, want) {
				t.Errorf("%q is missing in\n%.300s…", want, version)
			}
		}
	}
}

// The wording agreed in the plan.
const (
	why     = "Why does this take about 7 weeks?"
	whyLong = "Sending your requests takes two to five days. After that, companies legally have one month to answer, and some reply late. We wait 45 days so your summary shows real results instead of a long list of open requests. You don't need to do anything in the meantime. You'll get an email when your summary is ready."
)

func TestWhy(t *testing.T) {
	c := &config.Config{ReplyWait: 45 * 24 * time.Hour, DailyPerUser: 200, DailyTotal: 400, MaxActive: 2}
	for _, companies := range []int{214, 822} { // the fewest without and the most with US companies
		if title, text := Why(c, companies); title != why || text != whyLong {
			t.Errorf("%s\n%s", title, text)
		}
	}
	c.DailyTotal = 50 // the first week
	if title, text := Why(c, 231); title != "Why does this take about 8 weeks?" || !strings.HasPrefix(text, "Sending your requests takes up to 10 days.") {
		t.Errorf("%s\n%s", title, text)
	}
	c.MaxActive = 1
	if title, text := Why(c, 231); title != why || text != whyLong {
		t.Errorf("%s\n%s", title, text)
	}
	c.ReplyWait = 60 * 24 * time.Hour
	if title, text := Why(c, 231); title != "Why does this take about 9 weeks?" || !strings.Contains(text, "We wait 60 days") {
		t.Errorf("%s\n%s", title, text)
	}
}

func TestSendErrors(t *testing.T) {
	w, g, s := setup(t)
	m := store.Mail{To: "zoe@private.example", CreatedAt: day, Message: w.Confirm(nil, "abc")}

	g.Refuse(func(_, _ string) error { return testmail.ErrNoUser })
	if err := s.Send(t.Context(), m); !errors.Is(err, ErrRefused) {
		t.Errorf("unknown recipient: %v", err)
	}
	g.Refuse(func(_, _ string) error { return testmail.ErrLimit })
	if err := s.Send(t.Context(), m); err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrLogin) {
		t.Errorf("limit: %v, want an error that passes", err)
	}
	g.Refuse(nil)
	if err := s.Check(t.Context()); err != nil {
		t.Errorf("check: %v", err)
	}
	g.RefuseLogin(true)
	for what, err := range map[string]error{"check": s.Check(t.Context()), "send": s.Send(t.Context(), m)} {
		if !errors.Is(err, ErrLogin) || strings.Contains(err.Error(), g.Address) {
			t.Errorf("%s with a wrong password: %v", what, err)
		}
	}
	g.Stop()
	if err := s.Check(t.Context()); err == nil || errors.Is(err, ErrLogin) {
		t.Errorf("server gone: %v", err)
	}
	if n := len(g.Emails()); n != 0 {
		t.Errorf("%d emails arrived", n)
	}
}

// The address may be mistyped, so a stranger may read this.
func TestConfirmSaysNothingAboutThePerson(t *testing.T) {
	w, _, _ := setup(t)
	m := w.Confirm(run(), "SECRET")
	if !strings.Contains(m.Text, "https://expunge.example.com/confirm/SECRET\n") || !strings.Contains(m.HTML, `href="https://expunge.example.com/confirm/SECRET"`) {
		t.Errorf("no link in\n%s", m.Text)
	}
	for _, private := range []string{"Zoë", "Müller", "Germany", "zoe@"} {
		if strings.Contains(m.Text+m.HTML, private) {
			t.Errorf("the email mentions %q", private)
		}
	}
}

func TestSummary(t *testing.T) {
	w, _, _ := setup(t)
	var requests []store.Request
	add := func(n int, us bool, g results.Group, url string) {
		for range n {
			requests = append(requests, store.Request{Name: "Müller & <Söhne> " + string(g), State: store.RequestSent, Result: string(g), ResultURL: url, US: us})
		}
	}
	add(38, false, results.Deleted, "")
	add(36, false, results.NoData, "")
	add(8, false, results.Rejected, "")
	add(126, false, results.NoResponse, "")
	add(14, false, results.Skipped, "https://acme.example/form?a=1&b=2")
	add(6, false, results.Open, "")
	add(3, false, results.NotDelivered, "")
	s := results.Summarize(requests)
	m := w.Summary(run(), s)
	for _, want := range []string{
		"It started on 11 January 2027 and ended on 27 February 2027.",
		"Brokers contacted:               231\n", "Deleted:                          38\n", "Not delivered:                     3\n",
		"- Müller & <Söhne> skipped: https://acme.example/form?a=1&b=2\n", "removed from Expunge on 29 March 2027", ReportedNote,
	} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("%q is missing", want)
		}
	}
	if strings.Contains(m.HTML, "<Söhne>") || !strings.Contains(m.HTML, `href="https://acme.example/form?a=1&amp;b=2"`) {
		t.Error("the HTML version isn't escaped")
	}
	if strings.Contains(m.Text, "US companies") {
		t.Error("US companies are mentioned although none were contacted")
	}

	add(100, true, results.NoResponse, "")
	m = w.Summary(run(), results.Summarize(requests))
	for _, want := range []string{"Brokers contacted:               331\n", "US companies\n------------", "US: No response (100)", "Europe and worldwide: No response (126)"} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("with US companies, %q is missing", want)
		}
	}
}

func TestDrySummary(t *testing.T) {
	w, _, _ := setup(t)
	r := run()
	r.DryRun = true
	m := w.Summary(r, results.Summarize([]store.Request{{Name: "Acme", State: store.RequestSent}, {Name: "Bravo", State: store.RequestSent}}))
	for _, want := range []string{"No company was contacted", "2 companies", "Acme, Bravo"} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("%q is missing in\n%s", want, m.Text)
		}
	}
	if strings.Contains(m.Text, "No response") {
		t.Error("a test run reports results")
	}
}

func TestSendingDays(t *testing.T) {
	for _, tt := range []struct{ perUser, total, active, n, want int }{
		{200, 400, 2, 231, 2}, {200, 400, 2, 795, 4}, {200, 400, 2, 821, 5}, // as in the plan
		{200, 50, 1, 231, 5}, {200, 50, 1, 795, 16}, // week 1
		{200, 50, 2, 1, 1},
	} {
		c := &config.Config{DailyPerUser: tt.perUser, DailyTotal: tt.total, MaxActive: tt.active}
		if got := SendingDays(c, tt.n); got != tt.want {
			t.Errorf("%+v: %d days", tt, got)
		}
	}
}
