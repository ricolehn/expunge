package web

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

// The server isn't in UTC, so that a time in the wrong zone doesn't go unnoticed.
func init() { time.Local = time.FixedZone("CET", 60*60) }

// site is the website without a worker, with a clock the test can move.
type site struct {
	*testing.T
	cfg     *config.Config
	store   *store.Store
	srv     *httptest.Server
	handler http.Handler
	clock   time.Time
	log     *logs
	woken   int
	tested  int // how often somebody has started the mail test
}

// logs collects what is logged.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logs) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func start(t *testing.T, change func(*config.Config)) *site {
	t.Helper()
	list, err := brokers.Load("full")
	if err != nil {
		t.Fatal(err)
	}
	s := prepare(t, change)
	s.clock = time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	s.open(list, func() { s.woken++ })
	return s
}

// prepare makes everything but the website itself.
func prepare(t *testing.T, change func(*config.Config)) *site {
	t.Helper()
	t.Parallel()
	s := &site{T: t, log: &logs{}}
	s.srv = httptest.NewUnstartedServer(nil)
	base, _ := url.Parse("http://" + s.srv.Listener.Addr().String() + "/")
	s.cfg = &config.Config{
		BaseURL: base, Secret: []byte("0123456789abcdef0123456789abcdef"), OperatorName: "Olivia Operator", AdminEmail: "admin@operator.example",
		Mail:       config.Mail{Address: "ourexpunge@gmail.com", SMTPHost: "smtp.gmail.com"},
		BrokerList: "full", BrokerRegions: []string{"eu"}, OfferUS: true, ExcludedCategories: []string{"financial-b2b", "requires-id"},
		DailyPerUser: 200, DailyTotal: 400, MaxActive: 2, ReplyWait: 45 * day, DeleteAfter: 30 * day, DataDir: t.TempDir(),
	}
	if change != nil {
		change(s.cfg)
	}
	s.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) })
	s.srv.Start()
	t.Cleanup(s.srv.Close)
	return s
}

// open starts the website, also again after a restart.
func (s *site) open(list *brokers.List, wake func()) {
	s.Helper()
	db, err := store.Open(s.cfg.Database(), s.cfg.Secret)
	s.ok(err)
	s.Cleanup(func() { _ = db.Close() })
	db.Now = func() time.Time { return s.clock }
	s.store = db
	s.handler, err = (&Server{Config: s.cfg, Store: db, Brokers: list, Log: s.logger(), Wake: wake, TestMail: func(context.Context) error { s.tested++; return nil }}).Handler()
	s.ok(err)
}

func (s *site) logger() *slog.Logger { return slog.New(slog.NewTextHandler(s.log, nil)) }

func (s *site) ok(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

// invite makes a personal link and returns its address.
func (s *site) invite(label string) string {
	s.Helper()
	t, err := s.store.CreateToken(s.Context(), label)
	s.ok(err)
	return "/t/" + t.Link
}

// browser is one person's browser on one page.
type browser struct {
	*site
	c      *http.Client
	home   string      // the personal link
	head   http.Header // sent with every request
	status int
	path   string
	page   string // as it was sent
	text   string // as it is read
}

func (s *site) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{site: s, c: &http.Client{Jar: jar}, head: http.Header{}}
}

var (
	tags    = regexp.MustCompile(`(?s)<(script|style|title)\b.*?</(script|style|title)>|<[^>]*>`)
	spaces  = regexp.MustCompile(`\s+`)
	forms   = regexp.MustCompile(`(?s)<form\b([^>]*)>(.*?)</form>`)
	buttons = regexp.MustCompile(`(?s)<button\b[^>]*>(.*?)</button>`)
	inputs  = regexp.MustCompile(`(?s)<input\b([^>]*)>|<textarea\b([^>]*)>(.*?)</textarea>|<select\b([^>]*)>(.*?)</select>`)
	chosen  = regexp.MustCompile(`<option value="([^"]*)" selected>`)
)

func readable(page string) string {
	return strings.TrimSpace(spaces.ReplaceAllString(html.UnescapeString(tags.ReplaceAllString(page, " ")), " "))
}

func attr(tag, name string) string {
	m := regexp.MustCompile(`\b` + name + `="([^"]*)"`).FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

func (b *browser) do(method, path string, form url.Values) *browser {
	b.Helper()
	if !strings.HasPrefix(path, "http") {
		path = b.srv.URL + path
	}
	req, err := http.NewRequestWithContext(b.Context(), method, path, strings.NewReader(form.Encode()))
	b.ok(err)
	for k, v := range b.head {
		req.Header[k] = v
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := b.c.Do(req)
	b.ok(err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	b.ok(err)
	b.status, b.path, b.page = res.StatusCode, res.Request.URL.Path, string(body)
	b.text = readable(b.page)
	if b.status == http.StatusInternalServerError {
		b.Errorf("%s %s failed:\n%s", method, path, b.log)
	}
	return b
}

func (b *browser) get(path string) *browser { b.Helper(); return b.do(http.MethodGet, path, nil) }

// press fills in the form with this button as somebody would, and sends it.
// An empty value empties a field or removes a tick.
func (b *browser) press(button string, fill map[string]string) *browser {
	b.Helper()
	for _, f := range forms.FindAllStringSubmatch(b.page, -1) {
		if m := buttons.FindStringSubmatch(f[2]); m == nil || readable(m[1]) != button {
			continue
		}
		v := url.Values{}
		known := map[string]bool{}
		for _, i := range inputs.FindAllStringSubmatch(f[2], -1) {
			tag, value := i[1]+i[2]+i[4], attr(i[1], "value")
			name := attr(tag, "name")
			if i[2] != "" {
				value = html.UnescapeString(strings.TrimPrefix(i[3], "\n"))
			}
			if i[4] != "" {
				value = ""
				if m := chosen.FindStringSubmatch(i[5]); m != nil {
					value = m[1]
				}
			}
			tick := attr(tag, "type") == "checkbox"
			set := !tick || strings.Contains(tag, " checked")
			if x, ok := fill[name]; ok {
				set = !tick || x != ""
				if !tick {
					value = x
				}
			}
			known[name] = true
			if set {
				v.Set(name, value)
			}
		}
		for name := range fill {
			if !known[name] {
				b.Fatalf("the form on %s has no field %q", b.path, name)
			}
		}
		action := attr(f[1], "action")
		if attr(f[1], "method") != "post" || action == "" {
			b.Fatalf("the form for %q on %s doesn't say where it goes", button, b.path)
		}
		return b.do(http.MethodPost, action, v)
	}
	b.Fatalf("there is no button %q on %s:\n%s", button, b.path, b.text)
	return nil
}

func (b *browser) at(path string) *browser {
	b.Helper()
	if b.path != path {
		b.Fatalf("on page %s instead of %s:\n%s", b.path, path, b.text)
	}
	return b
}

func (b *browser) shows(texts ...string) *browser {
	b.Helper()
	for _, t := range texts {
		if !strings.Contains(b.text, t) {
			b.Errorf("%s doesn't show %q:\n%s", b.path, t, b.text)
		}
	}
	return b
}

func (b *browser) hides(texts ...string) *browser {
	b.Helper()
	for _, t := range texts {
		if strings.Contains(b.page, t) || strings.Contains(b.page, html.EscapeString(t)) || strings.Contains(b.text, t) {
			b.Errorf("%s shows %q:\n%s", b.path, t, b.text)
		}
	}
	return b
}

// login opens a new personal link.
func (s *site) login(label string) *browser {
	s.Helper()
	b := s.browser()
	b.home = s.invite(label)
	return b.again()
}

// again opens the same link again.
func (b *browser) again() *browser { b.Helper(); return b.get(b.home) }

func (b *browser) run() *store.Run {
	b.Helper()
	u, _ := url.Parse(b.srv.URL)
	name := "expunge"
	for _, c := range b.c.Jar.Cookies(u) {
		if c.Name == name {
			r, err := b.store.Session(b.Context(), c.Value)
			b.ok(err)
			return r
		}
	}
	b.Fatal("not logged in")
	return nil
}

// private is everything in the example that must not be shown again after the
// form is sent, and must never be logged.
var private = []string{"Zoë", "Sørensen", "Maiden", "zoe@", "old.zoe", "private.example", "123 4567", "Secret Street", "Lindau", "Bavaria", "88131", "Old Street", "1990-04-23", "23 April 1990"}

// details fills in the whole form.
func (b *browser) details(country string) *browser {
	b.Helper()
	return b.at("/details").press("Continue", map[string]string{"first_name": "Zoë", "last_name": "Sørensen-Müller", "previous_names": "Zoë Maiden", "country": country,
		"email": "zoe@private.example", "other_emails": "old.zoe@private.example", "phone": "+49 30 123 4567",
		"street": "Secret Street 1", "postal_code": "88131", "city": "Lindau", "state": "Bavaria", "previous_addresses": "Old Street 2, Hamburg", "birth_date": "1990-04-23"})
}

// choose answers the question about US companies, if there is one.
func (b *browser) choose(us bool) *browser {
	b.Helper()
	if !b.cfg.OfferUS {
		return b
	}
	return b.at("/us").press("Continue", map[string]string{"us": map[bool]string{true: "yes"}[us]})
}

// sign signs with the right name.
func (b *browser) sign() *browser {
	b.Helper()
	return b.at("/sign").press("Sign", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/email")
}

// confirm opens the link in the newest email.
func (b *browser) confirm() *browser {
	b.Helper()
	return b.get(b.link(b.run().ID)).press("Yes, that was me. Start now", nil).at("/status")
}

// link returns the newest confirmation link that would be sent.
func (s *site) link(run string) string {
	s.Helper()
	var m store.Mail
	if r, err := s.store.Run(s.Context(), run); err == nil && r.DryRun {
		all, err := s.store.ShownMail(s.Context(), run)
		s.ok(err)
		m = all[0]
	} else {
		for {
			next, err := s.store.DueMail(s.Context())
			if err != nil {
				break
			}
			m = next
			s.ok(s.store.MailSent(s.Context(), m.ID))
		}
	}
	l := regexp.MustCompile(`http\S+/confirm/\S+`).FindString(m.Text)
	if l == "" {
		s.Fatalf("no link in %q", m.Text)
	}
	return l
}

// signed brings somebody up to the queue.
func (s *site) signed(label string, us bool) *browser {
	s.Helper()
	b := s.login(label).details("DE").choose(us)
	// everyone has an address of their own
	b.get("/details").press("Continue", map[string]string{"email": "zoe@" + strings.ToLower(label) + ".private.example"})
	return b.sign().confirm()
}

const password = "correct horse battery"

// admin opens the dashboard and chooses the password.
func (s *site) admin() *browser {
	s.Helper()
	s.ok(s.store.OpenSetup(s.Context()))
	return s.browser().get("/admin").press("Save and open the dashboard", map[string]string{"password": password, "again": password}).at("/admin")
}

var noMail = func(*store.Run, string) store.Message { return store.Message{Subject: "x", Text: "x", HTML: "x"} }

// begin starts the next run with n European and us American companies.
func (s *site) begin(n, us int) {
	s.Helper()
	_, err := s.store.Promote(s.Context(), s.cfg.MaxActive, s.cfg.DryRun, func(*store.Run) []brokers.Broker {
		var out []brokers.Broker
		for i := range n + us {
			b := brokers.Broker{ID: fmt.Sprintf("b%03d", i), Name: fmt.Sprintf("Company <%d>", i), Email: fmt.Sprintf("p@c%d.example", i), Website: fmt.Sprintf("https://c%d.example", i), Region: "eu"}
			if i >= n {
				b.Region = "us"
			}
			out = append(out, b)
		}
		return out
	}, noMail)
	s.ok(err)
}

// answer contacts one company after another, with these results.
func (s *site) answer(run string, groups ...results.Group) {
	s.Helper()
	for _, g := range groups {
		q, err := s.store.Claim(s.Context(), run, store.Limits{PerPerson: 1000, Total: 1000})
		s.ok(err)
		s.ok(s.store.Settle(s.Context(), run, q.BrokerID, store.Outcome{State: store.RequestSent, MessageID: q.BrokerID + "@x", Records: 1}))
		s.ok(s.store.SaveReplies(s.Context(), run, []store.Reply{{BrokerID: q.BrokerID, Result: string(g), ResultURL: "https://form.example/" + q.BrokerID}}))
	}
}

func (s *site) complete(run string) {
	s.Helper()
	_, err := s.store.FinishSending(s.Context(), run)
	s.ok(err)
	requests, err := s.store.Requests(s.Context(), run)
	s.ok(err)
	sum := results.Summarize(requests)
	s.ok(s.store.Complete(s.Context(), run, sum.Totals(), func(r *store.Run, _ string) store.Message {
		return mail.NewWriter(time.Time{}, s.cfg, s.clock).Summary(r, sum)
	}))
}
