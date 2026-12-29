package mail

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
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
	return NewWriter(time.Time{}, c, day), g, &Sender{Host: g.Host, Port: g.SMTPPort, Login: g.Address, Password: g.Password, ReplyTo: c.AdminEmail, Domain: base.Host, TLS: testTLS(g)}
}

func run() *store.Run {
	return &store.Run{ID: "r", Tag: "k7m2q9tz", Link: "PERSONAL", Details: person.Details{FirstName: "Zoë", LastName: "Müller", Country: "DE", Email: "zoe@private.example"},
		StartedAt: day, SentAt: day.Add(48 * time.Hour), FinishedAt: day.Add(47 * 24 * time.Hour)}
}

func TestSend(t *testing.T) {
	w, g, s := setup(t)
	m := store.Mail{ID: 7, Tag: "k7m2q9tz", Kind: store.KindStarted, To: "zoe@private.example", CreatedAt: day, Message: w.Started(run(), 231, 0)}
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
		for _, want := range []string{"Hello Zoë,", "231 companies", why, whyLong, "27 February 2027", "US companies: no", "https://expunge.example.com/t/PERSONAL"} {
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
	c := &config.Config{ReplyWait: 45 * 24 * time.Hour, DailyPerUser: 200, MaxActive: 2}
	about := func(first time.Time, companies int, wantTitle, wantText string) {
		t.Helper()
		if title, text := NewWriter(first, c, day).Why(companies); title != wantTitle || !strings.HasPrefix(text, wantText) {
			t.Errorf("%s\n%s\nwant %s\n%s", title, text, wantTitle, wantText)
		}
	}
	old := day.AddDate(0, 0, -30)               // the warm-up is over
	for _, companies := range []int{214, 822} { // the fewest without and the most with US companies
		about(old, companies, why, whyLong)
	}
	about(time.Time{}, 231, "Why does this take about 8 weeks?", "Sending your requests takes up to 9 days.") // the first run of all
	c.MaxActive = 1
	about(time.Time{}, 231, why, whyLong)
	c.MaxActive, c.DailyTotal = 2, 50
	about(old, 231, "Why does this take about 8 weeks?", "Sending your requests takes up to 10 days.")
	c.DailyTotal, c.ReplyWait = 400, 60*24*time.Hour
	about(old, 231, "Why does this take about 9 weeks?", strings.Replace(whyLong, "45", "60", 1))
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

// If somebody else had the old link, the address may be theirs. So the emails
// don't give away the new one.
func TestReplacedLinkIsNotSent(t *testing.T) {
	w, _, _ := setup(t)
	for _, replaced := range []bool{false, true} {
		r := run()
		r.Replaced = replaced
		for _, m := range []store.Message{w.Queued(r, 2), w.Started(r, 231, 0), w.Summary(r, exampleResults("https://acme.example/form"))} {
			for _, content := range []string{m.Text, m.HTML} {
				if strings.Contains(content, "PERSONAL") == replaced || strings.Contains(content, "your personal link") == replaced || !strings.Contains(content, "https://expunge.example.com/") {
					t.Errorf("%s, replaced: %v\n%s", m.Subject, replaced, content)
				}
			}
		}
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

// A test run shows what the result will look like, and says that it isn't one.
func TestDrySummary(t *testing.T) {
	w, _, _ := setup(t)
	r := run()
	r.DryRun = true
	m := w.Summary(r, results.Summarize([]store.Request{{Name: "Acme", State: store.RequestSent, Result: string(results.Deleted)}, {Name: "Bravo", State: store.RequestSent, Result: string(results.NoResponse)}}))
	for _, want := range []string{"No company was contacted.", "would have written to 2 companies", "The answers below are made up", "Deleted:                           1\n", "Deleted (1)\n"} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("%q is missing in\n%s", want, m.Text)
		}
	}
	if m.Subject != "Your Expunge test run is complete" {
		t.Errorf("subject %q", m.Subject)
	}
}

// The answer to "is my data gone?" comes first, with all the numbers.
func TestSummaryAnswersTheQuestion(t *testing.T) {
	w, _, _ := setup(t)
	m := w.Summary(run(), exampleResults("https://acme.example/form"))
	for _, want := range []string{"74 of 231 companies say your data is gone", "14 companies want something from you", "https://expunge.example.com/t/PERSONAL"} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("%q is missing in\n%.1500s", want, m.Text)
		}
	}
	if !strings.Contains(m.HTML, "74 of 231 companies say your data is gone.</div>") {
		t.Error("the preview in the inbox doesn't say it")
	}
	at := -1
	for _, a := range results.Answers {
		i := strings.Index(m.HTML, a.Title(true))
		if i <= at {
			t.Errorf("%q is missing or in the wrong place", a.Title(true))
		}
		at = i
	}
	if w := regexp.MustCompile(`<td class="(gone|yours|refused|unclear)" width="(\d+)%"`).FindAllStringSubmatch(m.HTML, -1); len(w) != 4 {
		t.Errorf("the bar has %d parts: %v", len(w), w)
	} else {
		sum := 0
		for _, p := range w {
			n, _ := strconv.Atoi(p[2])
			sum += n
		}
		if sum != 100 {
			t.Errorf("the bar is %d%% wide", sum)
		}
	}
}

// Gmail cuts off emails above about 100 KB, and the largest run has more than
// 800 companies.
func TestLongestSummary(t *testing.T) {
	w, _, _ := setup(t)
	var all []store.Request
	for i := range 830 {
		q := store.Request{Name: fmt.Sprintf("Quite A Long Company Name %d Ltd.", i), State: store.RequestSent, Result: string(results.Groups[i%len(results.Groups)]), US: i > 250}
		if i%len(results.Groups) == 4 {
			q.ResultURL = "https://www.quite-a-long-company-name.example/privacy/opt-out-form?id=" + strconv.Itoa(i)
		}
		all = append(all, q)
	}
	if n := len(w.Summary(run(), results.Summarize(all)).HTML); n > 100_000 {
		t.Errorf("%d bytes", n)
	}
}

// The admin gets every kind once. Nothing in there may lead anywhere real.
func TestExamples(t *testing.T) {
	w, g, s := setup(t)
	w.Config.Mail = config.Mail{Address: g.Address}
	all := w.Examples()
	if len(all) != 6 {
		t.Fatalf("%d kinds", len(all))
	}
	x, err := s.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range all {
		if err := x.Send(store.Mail{ID: int64(i), Kind: store.KindAdmin, To: "admin@operator.example", CreatedAt: day, Message: e.Message}); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.Close(); err != nil {
		t.Error(err)
	}
	got, ids := g.To("admin@operator.example"), map[string]bool{}
	for i, e := range got {
		ids[e.MessageID] = true
		if !strings.HasPrefix(e.Subject, fmt.Sprintf("Example %d of 6: ", i+1)) || !strings.HasPrefix(e.Text, fmt.Sprintf("*** Example %d of 6.", i+1)) || !strings.Contains(e.HTML, fmt.Sprintf(">Example %d of 6.", i+1)) {
			t.Errorf("not marked as an example: %q\n%.200s", e.Subject, e.Text)
		}
		for _, l := range regexp.MustCompile(`https?://[^\s"<)]+`).FindAllString(e.Text+e.HTML, -1) {
			if l != "https://expunge.example.com/example" {
				t.Errorf("%s has a link to %s", e.Subject, l)
			}
		}
	}
	if len(got) != 6 || len(ids) != 6 {
		t.Errorf("%d emails with %d different Message-IDs", len(got), len(ids))
	}
	for i, want := range []string{"Was that you?", "You are number 2 in the queue", "Expunge is now asking 231 companies", "74 of 231", "This is what a notice looks like", "Dear Example Company privacy team"} {
		if !strings.Contains(all[i].Message.Text, want) {
			t.Errorf("%s: %q is missing in\n%s", all[i].Name, want, all[i].Message.Text)
		}
	}
}
