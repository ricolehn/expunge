package web

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

// The texts agreed in the plan, word for word.
const (
	planWhy = "Why does this take about 7 weeks? Sending your requests takes two to five days. After that, companies legally have one month to answer, and some reply late. " +
		"We wait 45 days so your summary shows real results instead of a long list of open requests. You don't need to do anything in the meantime. You'll get an email when your summary is ready."
	planUS = "Also contact US companies? We always contact about 215 to 260 European and worldwide companies. You can add about 550 US companies. " +
		"For: data crosses borders. US advertising and marketing companies can have data about people in Europe. " +
		"Against: many of them probably have nothing about you, and each one receives the details you entered. " +
		"Less certain: European privacy law is harder to enforce in the US, so more of them may ignore the request. " +
		"Slower: sending takes 2 to 3 days longer. " +
		"This makes most sense if you have lived in the US or use many US services. If you're not sure, leave it off. Yes, also contact US companies"
	everyone = "Every company we contact gets all the details you enter , also the ones that have nothing about you."
)

func TestFromLoginToSignature(t *testing.T) {
	s := start(t, nil)
	b := s.browser().get("/").shows("Your access token", "Olivia Operator", "Privacy notice").hides("My data", "Log out", "Test run")
	b.press("Log in", map[string]string{"token": " " + strings.ToLower(s.token("Zoë"))}).at("/details/name")

	b.shows("My data", "Log out", everyone, planWhy, "Expunge never asks for ID documents, ID numbers or passwords", "about 215 to 260 companies")
	b.press("Continue", map[string]string{"first_name": "Zoë", "last_name": "Sørensen-Müller", "previous_names": "Zoë Maiden\n\nZoë Other", "country": "DE"})
	b.at("/details/contact").shows(everyone, planWhy)
	b.press("Continue", map[string]string{"email": "zoe@private.example"})
	b.at("/details/address").shows(everyone, planWhy).press("Continue", nil)
	b.at("/details/check").shows("Zoë Sørensen-Müller", "Zoë Maiden", "Zoë Other", "Germany", "zoe@private.example", "Every company we contact gets all of these details")

	// go back and correct something
	b.get("/details/contact?then=check").press("Continue", map[string]string{"phone": "+49 30 123 4567"}).at("/details/check").shows("+49 30 123 4567")
	b.get("/details/name").press("Continue", nil).at("/details/contact")
	if b.get("/details/check"); b.run().State != store.StateDraft || !b.run().SubmittedAt.IsZero() || s.woken != 0 {
		t.Fatal("something happened before the form was sent")
	}

	b.press("Yes, send me the confirmation link", nil).at("/email").shows("z•••@p•••.example", "48 hours")
	if s.woken != 1 {
		t.Error("nobody was told to send the link")
	}
	link := s.link(b.run().ID)
	b.get(link).shows("Is this your email address?", "z•••@p•••.example", "Nothing will happen")
	if !b.run().ConfirmedAt.IsZero() {
		t.Fatal("opening the link is enough, so a mail scanner confirms addresses")
	}
	b.press("Yes, it's mine", nil).at("/us")

	b.shows(planUS, "For Germany, that's 231 companies, and 564 more in the US")
	if strings.Contains(b.page, "checked") {
		t.Error("the box about US companies isn't off")
	}
	b.press("Continue", map[string]string{"us": "yes"}).at("/sign").shows("795 companies", "This covers about 231 European and worldwide companies. US companies: yes, about 564 more.", "US companies are included", planWhy)
	b.get("/us").press("Continue", map[string]string{"us": ""}).at("/sign")
	b.shows("231 companies", "US companies: no.", "US companies are not included", "name, email address, country, previous names and phone number")
	b.shows("Dear Example Company privacy team", "Under Article 17 of the General Data Protection Regulation", "Z••• S•••")

	b.press("Sign and start", nil).at("/sign").shows("Please tick the box if you agree.", "Please type your first and last name.")
	b.press("Sign and start", map[string]string{"agree": "yes", "name": "Zoë Miller"}).at("/sign").shows("This isn't the name you entered")
	if b.status != http.StatusUnprocessableEntity || !strings.Contains(b.page, "checked") || !strings.Contains(b.page, `value="Zoë Miller"`) {
		t.Error("what was entered is lost")
	}
	if b.run().State != store.StateDraft {
		t.Fatal("signed with the wrong name")
	}
	b.press("Sign and start", map[string]string{"name": " zoë  sørensen-MÜLLER "}).at("/status").shows("You are next", planWhy, "Summary expected around", "not included")

	r := b.run()
	if r.State != store.StateQueued || r.US || r.SignedName != "zoë sørensen-MÜLLER" || !strings.Contains(r.Authorization, "US companies: no.") || !strings.HasPrefix(r.Authorization, "I authorize Expunge to ask data brokers on my behalf") {
		t.Errorf("stored: %+v", r)
	}
	if s.log.String() != "" {
		t.Errorf("log: %s", s.log)
	}
}

// Everything the website does without a fitting state of the run leads to the
// right page and changes nothing.
func TestOnlyInOrder(t *testing.T) {
	s := start(t, nil)
	stages := []struct {
		name  string
		home  string
		opens []string // besides /data and /privacy
		make  func() *browser
	}{
		{"new", "/details/name", []string{"/details/name", "/details/contact", "/details/address"}, func() *browser { return s.login("A") }},
		{"filled in", "/details/check", []string{"/details/name", "/details/contact", "/details/address", "/details/check"}, func() *browser { return s.login("B").details("FR") }},
		{"submitted", "/email", []string{"/email"}, func() *browser {
			return s.login("C").details("FR").press("Yes, send me the confirmation link", nil)
		}},
		{"confirmed", "/us", []string{"/us"}, func() *browser {
			b := s.login("D").details("FR").press("Yes, send me the confirmation link", nil)
			return b.get(s.link(b.run().ID)).press("Yes, it's mine", nil)
		}},
		{"US chosen", "/sign", []string{"/us", "/sign"}, func() *browser {
			b := s.login("E").details("FR").press("Yes, send me the confirmation link", nil)
			return b.get(s.link(b.run().ID)).press("Yes, it's mine", nil).press("Continue", map[string]string{"us": "yes"})
		}},
		{"queued", "/status", []string{"/us", "/status"}, func() *browser { return s.signed("F", false) }},
		{"sending", "/status", []string{"/status"}, func() *browser { b := s.signed("G", true); s.beginOnly(b); return b }},
		{"waiting", "/status", []string{"/status"}, func() *browser {
			b := s.signed("H", true)
			s.beginOnly(b)
			s.answer(b.run().ID, results.Deleted, results.NoResponse)
			_, err := s.store.FinishSending(s.Context(), b.run().ID)
			s.ok(err)
			return b
		}},
		{"complete", "/result", []string{"/result"}, func() *browser {
			b := s.signed("I", true)
			s.beginOnly(b)
			s.answer(b.run().ID, results.Deleted, results.NoResponse)
			s.complete(b.run().ID)
			return b
		}},
		{"cancelled", "/status", []string{"/status"}, func() *browser {
			b := s.signed("J", true)
			return b.get("/data").press("Cancel my run", nil)
		}},
	}
	pages := []string{"/details/name", "/details/contact", "/details/address", "/details/check", "/email", "/us", "/sign", "/status", "/result"}
	// Each of these would move the run on if the state allowed it.
	posts := []struct {
		path string
		form url.Values
		in   []string // where it's allowed
	}{
		{"/details/name", url.Values{"first_name": {"Other"}, "last_name": {"Name"}, "country": {"AT"}}, []string{"new", "filled in"}},
		{"/submit", nil, []string{"filled in"}},
		{"/email/resend", nil, []string{"submitted"}},
		{"/email/change", url.Values{"email": {"other@private.example"}}, []string{"submitted", "confirmed", "US chosen"}},
		{"/start-over", nil, []string{"new", "filled in", "submitted", "confirmed", "US chosen"}},
		{"/us", nil, []string{"confirmed", "US chosen"}},
		{"/sign", url.Values{"agree": {"yes"}, "name": {"Zoë Sørensen-Müller"}, "us": {"yes"}}, []string{"US chosen", "queued"}},
		{"/data/cancel", nil, []string{"queued", "sending", "waiting"}},
	}
	for _, st := range stages {
		b := st.make()
		b.get("/").at(st.home)
		for _, p := range pages {
			want := st.home
			if slices.Contains(st.opens, p) {
				want = p
			}
			if b.get(p); b.path != want || b.status != http.StatusOK {
				t.Errorf("%s: %s leads to %s (%d), want %s", st.name, p, b.path, b.status, want)
			}
		}
		b.get("/data").at("/data").get("/privacy").at("/privacy").get("/result/").at("/result/")
		if b.status != http.StatusNotFound {
			t.Errorf("an unknown page answers with %d", b.status)
		}
		for _, p := range posts {
			if slices.Contains(p.in, st.name) {
				continue
			}
			before := b.run()
			b.do(http.MethodPost, p.path, p.form)
			if after := b.run(); !same(before, after) || b.path != st.home || b.status != http.StatusOK {
				t.Errorf("%s: %s leads to %s (%d) and changes\n%+v\nto\n%+v", st.name, p.path, b.path, b.status, before, after)
			}
		}
	}
	// and nothing at all without a login
	for _, p := range pages {
		s.browser().get(p).at("/").shows("Please log in again.")
	}
	for _, p := range append(posts, struct {
		path string
		form url.Values
		in   []string
	}{"/data/delete", url.Values{"sure": {"yes"}}, nil}) {
		s.browser().do(http.MethodPost, p.path, p.form).at("/").shows("Please log in again.")
	}
}

// beginOnly starts this run, whoever else is waiting.
func (s *site) beginOnly(b *browser) {
	s.Helper()
	s.cfg.MaxActive = 100
	for b.run().State == store.StateQueued {
		s.begin(1, 1)
	}
}

func same(a, b *store.Run) bool {
	x, y := *a, *b
	x.Details, y.Details = a.Details.Masked(), b.Details.Masked()
	return a.Details.FirstName == b.Details.FirstName && a.Details.Email == b.Details.Email && x.State == y.State && x.US == y.US && x.SubmittedAt.Equal(y.SubmittedAt) &&
		x.ConfirmedAt.Equal(y.ConfirmedAt) && x.SignedAt.Equal(y.SignedAt) && x.SignedName == y.SignedName && x.Authorization == y.Authorization && x.FinishedAt.Equal(y.FinishedAt)
}

// Once the form is sent, somebody who finds the token learns little.
func TestDetailsAreHidden(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").shows("Zoë Sørensen-Müller", "1990-04-23")
	b.get("/data").shows("Zoë Sørensen-Müller", "Secret Street 1, 88131, Lindau, Bavaria")
	b.get("/details/check").press("Yes, send me the confirmation link", nil).at("/email").hides(private...)
	b.get("/data").shows("Z••• S•••", "L•••", "••• 67", "Germany", "admin@operator.example").hides(private...)
	link := s.link(b.run().ID)
	b.get(link).hides(private...).press("Yes, it's mine", nil).hides(private...).press("Continue", nil).at("/sign").hides(private...)
	b.press("Sign and start", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/status").hides(private...)
	b.get("/us").hides(private...)
	s.begin(2, 0)
	b.get("/status").hides(private...)
	s.answer(b.run().ID, results.Rejected, results.Open)
	s.complete(b.run().ID)
	b.get("/result").at("/result").hides(private...).get("/data").shows("signed on 4 January 2027").hides(private...)
}

func TestLogin(t *testing.T) {
	s := start(t, nil)
	tok, secret, err := s.store.CreateToken(t.Context(), "Zoë")
	s.ok(err)
	b := s.browser().get("/").press("Log in", map[string]string{"token": "AAAAA-BBBBB"}).at("/login").shows("This token doesn't work")
	if b.status != http.StatusUnauthorized || strings.Contains(b.page, "AAAAA") {
		t.Errorf("status %d, or the typed token is shown again", b.status)
	}
	b.press("Log in", map[string]string{"token": secret}).at("/details/name").press("Log out", nil).at("/").shows("You are logged out.")
	b.get("/data").at("/")

	b.press("Log in", map[string]string{"token": secret}).at("/details/name")
	s.ok(s.store.RevokeToken(t.Context(), tok.ID))
	b.get("/data").at("/").press("Log in", map[string]string{"token": secret}).at("/login")

	b.get("/").press("Log in", map[string]string{"token": s.token("Yan")}).at("/details/name")
	s.clock = s.clock.Add(25 * time.Hour)
	b.get("/details/name").at("/").shows("Please log in again.")

	// Guessing is stopped, but not for others.
	guess := s.browser().get("/")
	guess.head.Set("X-Forwarded-For", "192.0.2.9, 203.0.113.5")
	for range maxLogins {
		guess.press("Log in", map[string]string{"token": "WRONG"}).shows("This token doesn't work")
	}
	good := s.token("Xaver")
	if guess.press("Log in", map[string]string{"token": good}).shows("Too many attempts"); guess.status != http.StatusTooManyRequests {
		t.Errorf("status %d", guess.status)
	}
	guess.head.Set("X-Forwarded-For", "198.51.100.7, 203.0.113.5") // only the proxy's own entry counts
	guess.press("Log in", map[string]string{"token": good}).shows("Too many attempts")
	s.clock = s.clock.Add(loginWindow)
	guess.press("Log in", map[string]string{"token": good}).at("/details/name")
}

func TestClient(t *testing.T) {
	for _, c := range []struct{ remote, header, want string }{
		{"203.0.113.5:4711", "", "203.0.113.5"},
		{"203.0.113.5:4711", "198.51.100.7", "203.0.113.5"}, // not from a proxy
		{"172.18.0.1:4711", "198.51.100.7", "198.51.100.7"},
		{"172.18.0.1:4711", "1.1.1.1, 198.51.100.7", "198.51.100.7"},
		{"172.18.0.1:4711", "", "172.18.0.1"},
		{"172.18.0.1:4711", "nonsense", "172.18.0.1"},
		{"127.0.0.1:4711", "2001:db8:1:2:3:4:5:6", "2001:db8:1:2::"},
		{"[::1]:4711", "::ffff:198.51.100.7", "198.51.100.7"},
		{"[2001:db8:1:2:ffff::1]:4711", "", "2001:db8:1:2::"},
		{"[fe80::1%eth0]:4711", "198.51.100.7", "198.51.100.7"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		if r.RemoteAddr = c.remote; c.header != "" {
			r.Header.Set("X-Forwarded-For", c.header)
		}
		if got := client(r); got != netip.MustParseAddr(c.want) {
			t.Errorf("%s with %q is %s, want %s", c.remote, c.header, got, c.want)
		}
	}
}

// Wrong and hostile entries come back marked, unharmed and unexecuted.
func TestMistakesInTheForm(t *testing.T) {
	s := start(t, nil)
	const evil = `"><script>alert('x')</script>`
	b := s.login("Zoë").press("Continue", map[string]string{"first_name": evil, "last_name": "", "previous_names": "</textarea>" + evil, "country": ""})
	b.at("/details/name").shows("Please check the marked fields.", "Please fill this in.", "Please choose your country.")
	if b.status != http.StatusUnprocessableEntity || strings.Contains(b.page, "<script>alert") || strings.Contains(b.page, "</textarea>\"") {
		t.Errorf("status %d:\n%s", b.status, b.page)
	}
	b.press("Continue", map[string]string{"last_name": "Q", "country": "CH"}).at("/details/name").shows("Please choose your country.")
	if b.run().Details.FirstName != "" {
		t.Error("wrong details are stored")
	}
	b.press("Continue", map[string]string{"country": "GB", "previous_names": ""}).at("/details/contact")
	if got := b.run().Details; got.FirstName != evil || got.Country != "GB" {
		t.Errorf("stored %+v", got)
	}
	b.press("Continue", map[string]string{"email": "nonsense", "other_emails": "fine@private.example\nalso nonsense", "phone": "call me"}).at("/details/contact")
	b.shows("This is not a complete email address.", "also nonsense: This is not", "Please enter only a phone number")
	b.press("Continue", map[string]string{"email": "OurExpunge+x@gmail.com", "other_emails": "", "phone": ""}).at("/details/contact")
	b.press("Continue", map[string]string{"email": "zoe@private.example"}).at("/details/address").press("Continue", map[string]string{"birth_date": "1790-01-01"}).at("/details/address").shows("Please enter a date")
	b.press("Continue", map[string]string{"birth_date": ""}).at("/details/check")
	if strings.Contains(b.page, "<script>alert") {
		t.Error("a name runs as a script")
	}

	b.do(http.MethodPost, "/details/name", url.Values{"first_name": {strings.Repeat("x", 70_000)}})
	if b.status != http.StatusBadRequest || !strings.Contains(b.text, "This was too much") {
		t.Errorf("a huge form gets %d: %s", b.status, b.text)
	}
	if b.get("/details/nothing"); b.status != http.StatusNotFound {
		t.Errorf("an unknown part of the form gets %d", b.status)
	}
	if s.log.String() != "" {
		t.Errorf("log: %s", s.log)
	}
}

func TestEmailAddress(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").press("Yes, send me the confirmation link", nil).at("/email")
	first := s.link(b.run().ID)
	b.press("Send a new link", nil).at("/email").shows("You can get one link per minute")
	s.clock = s.clock.Add(2 * time.Minute)
	b.press("Send a new link", nil).at("/email").shows("A new link is on its way")
	second := s.link(b.run().ID)
	b.get(first).shows("This link doesn't work any more")
	if b.status != http.StatusGone {
		t.Errorf("an old link gets %d", b.status)
	}

	s.clock = s.clock.Add(2 * time.Minute)
	b.get("/email").press("Change it and send a link", map[string]string{"email": "zoe.private.example"}).shows("This is not a complete email address.")
	if !strings.Contains(b.page, "<details class=\"quiet\" open>") {
		t.Error("the mistake is hidden in a closed box")
	}
	b.press("Change it and send a link", map[string]string{"email": "new@private.example"}).at("/email").shows("The address is changed", "n•••@p•••.example")
	b.get(second).shows("This link doesn't work any more")
	third := s.link(b.run().ID)

	// on a phone that isn't logged in
	phone := s.browser().get(third).press("Yes, it's mine", nil).shows("Your email address is confirmed", "Nothing is sent to any company before that").hides(private...)
	phone.get(third).shows("Your email address is confirmed")
	b.get("/email").at("/us")

	// two days later
	c := s.login("Yan").details("DE").press("Yes, send me the confirmation link", nil)
	late := s.link(c.run().ID)
	s.clock = s.clock.Add(48 * time.Hour)
	s.browser().get(late).shows("This link doesn't work any more")
	s.browser().get("/confirm/NONSENSE").shows("This link doesn't work any more")
}

func TestStartOver(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").press("Yes, send me the confirmation link", nil)
	link := s.link(b.run().ID)
	b.get(link).press("Yes, it's mine", nil).press("Continue", map[string]string{"us": "yes"}).at("/sign").press("Empty the form and start over", nil).at("/details/name")
	if r := b.run(); r.Details.FirstName != "" || r.Details.Email != "" || r.US || !r.ConfirmedAt.IsZero() {
		t.Errorf("not empty: %+v", r)
	}
	b.get(link).shows("This link doesn't work any more")
}

// Two runs for one address would write to every company twice.
func TestSameAddressTwice(t *testing.T) {
	s := start(t, nil)
	second := s.login("Second").details("DE").press("Yes, send me the confirmation link", nil)
	second.get(s.link(second.run().ID)).press("Yes, it's mine", nil).press("Continue", nil).at("/sign")
	third := s.login("Third").details("DE").press("Yes, send me the confirmation link", nil)
	link := s.link(third.run().ID)

	first := s.login("First").details("DE").press("Yes, send me the confirmation link", nil)
	first.get(s.link(first.run().ID)).press("Yes, it's mine", nil).press("Continue", nil).press("Sign and start", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/status")

	const busy = "There is already a run for this email address"
	second.press("Sign and start", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).shows(busy)
	third.get(link).press("Yes, it's mine", nil).shows(busy)
	if second.run().State != store.StateDraft || !third.run().ConfirmedAt.IsZero() {
		t.Error("it went on anyway")
	}
}

func TestQueueAndUSChoice(t *testing.T) {
	s := start(t, func(c *config.Config) { c.MaxActive = 1 })
	a := s.signed("Anna", false)
	s.begin(3, 0)
	s.clock = s.clock.Add(time.Minute)
	b := s.signed("Ben", true).shows("You are next", "one person at a time", "included")
	s.clock = s.clock.Add(time.Minute)
	c := s.signed("Cem", false).shows("You are number 2 in the queue", "not included")

	// The choice can change while waiting, but only with a new signature.
	c.get("/us").shows("a change needs your signature again", "You keep your place").press("Continue", map[string]string{"us": ""}).at("/status") // nothing new
	c.get("/us").press("Continue", map[string]string{"us": "yes"}).at("/sign").shows("US companies: yes, about 564 more.", "Until you sign it, the old one stays.").hides("start over")
	c.press("Sign and save", nil).at("/sign").shows("US companies: yes, about 564 more.", "Please tick the box", "Please type your first and last name")
	if c.run().US || !strings.Contains(c.run().Authorization, "US companies: no.") {
		t.Error("the choice is stored without a signature")
	}
	c.press("Sign and save", map[string]string{"agree": "yes", "name": "zoë sørensen-müller"}).at("/status").shows("You are number 2 in the queue")
	if r := c.run(); !r.US || !strings.Contains(r.Authorization, "US companies: yes, about 564 more.") || r.SignedName != "zoë sørensen-müller" {
		t.Errorf("stored: %+v", r)
	}
	c.get("/sign").at("/status")

	// Not once sending has started.
	if a.get("/status").shows("Your requests are being sent"); strings.Contains(a.page, `href="/us"`) {
		t.Error("offers to change the choice while sending")
	}
	s.answer(a.run().ID, results.NoResponse, results.NoResponse, results.NoResponse)
	_, err := s.store.FinishSending(t.Context(), a.run().ID)
	s.ok(err)
	b.get("/us").press("Continue", map[string]string{"us": ""}).at("/sign")
	s.begin(1, 1)
	b.press("Sign and save", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/status")
	if r := b.run(); !r.US || !strings.Contains(r.Authorization, "US companies: yes") {
		t.Error("the choice changed after sending had started")
	}
	c.get("/status").shows("You are next")
}

// Without the operator's offer, nobody sees the question.
func TestUSNotOffered(t *testing.T) {
	s := start(t, func(c *config.Config) { c.OfferUS = false })
	b := s.login("Zoë").details("FR").press("Yes, send me the confirmation link", nil)
	b.get(s.link(b.run().ID)).press("Yes, it's mine", nil).at("/sign").shows("US companies: no.").hides("/us")
	b.do(http.MethodPost, "/us", url.Values{"us": {"yes"}}).at("/sign")
	b.do(http.MethodPost, "/sign", url.Values{"us": {"yes"}, "agree": {"yes"}, "name": {"Zoë Sørensen-Müller"}}).at("/sign")
	if r := b.run(); r.US || r.State != store.StateDraft {
		t.Errorf("US companies were added anyway: %+v", r)
	}
	b.press("Sign and start", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/status")
	b.get("/privacy").hides("in the US")
}

var figure = regexp.MustCompile(`<span class="name">([^<]*)</span><strong>([\d,]+)</strong>`)

// figures reads the groups off a page.
func (b *browser) figures() map[string]string {
	out := map[string]string{}
	for _, m := range figure.FindAllStringSubmatch(b.page, -1) {
		if _, ok := out[m[1]]; !ok {
			out[m[1]] = m[2]
		}
	}
	return out
}

func TestStatusAndResult(t *testing.T) {
	s := start(t, nil)
	b := s.signed("Zoe", true)
	s.begin(8, 2)
	b.get("/status").shows("Your requests are being sent", "0 of 10").hides("Answers so far")
	all := []results.Group{results.Deleted, results.Deleted, results.NoData, results.Rejected, results.NoResponse, results.Skipped, results.Open, results.NotDelivered, results.Deleted, results.NoResponse}
	s.answer(b.run().ID, all[:4]...)
	b.get("/status").shows("4 of 10", "Answers so far", "Summary expected around", planWhy)
	if got := b.figures(); got["Deleted"] != "2" || got["No data about you"] != "1" || got["Rejected"] != "1" || got["No response yet"] != "0" || len(got) != 7 {
		t.Errorf("figures while sending: %v", got)
	}

	s.ok(errors.Join(s.store.SetMeta(t.Context(), "paused_why", "the mail server at smtp.example is angry"), s.store.SetMetaTime(t.Context(), "paused_until", s.clock.Add(20*time.Hour))))
	b.get("/status").shows("Sending is paused until 5 January 2027, 06:00 UTC", "It goes on by itself").hides("angry")
	s.ok(worker.Resume(t.Context(), s.store))
	b.get("/status").hides("paused")

	s.answer(b.run().ID, all[4:]...)
	_, err := s.store.FinishSending(t.Context(), b.run().ID)
	s.ok(err)
	b.get("/status").shows("Waiting for answers", "Day 1 of 45", "around 18 February 2027", planWhy)
	s.clock = s.clock.Add(44*day + time.Hour)
	b.again().at("/status").shows("Day 45 of 45")
	s.clock = s.clock.Add(3 * day)
	b.again().at("/status").shows("Day 45 of 45")

	s.complete(b.run().ID)
	b.get("/").at("/result").shows("Your run started on 4 January 2027 and ended on 20 February 2027.", "Brokers contacted 10", "is what the company told us", "are deleted on 22 March 2027",
		"European and worldwide companies 8 Deleted 2", "US companies 2 Deleted 1", "Company <0>")
	want := map[string]string{"Deleted": "3", "No data about you": "1", "Rejected": "1", "No response": "2", "Skipped, needed a manual step": "1", "Still open or unclear": "1", "Not delivered": "1"}
	got := b.figures()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s on the page, want %s", k, got[k], v)
		}
	}
	if !strings.Contains(b.page, `<a href="https://form.example/b005" target="_blank" rel="noopener noreferrer">`) || strings.Count(b.page, "https://form.example/") != 1 {
		t.Error("the skipped company needs a link, and only that one")
	}

	// the email says the same
	m, err := s.store.DueMail(t.Context())
	for err == nil && m.Kind != store.KindSummary {
		s.ok(s.store.MailSent(t.Context(), m.ID))
		m, err = s.store.DueMail(t.Context())
	}
	s.ok(err)
	for k, v := range want {
		if !regexp.MustCompile(regexp.QuoteMeta(k) + `:?\s+` + v + `\b`).MatchString(m.Text) {
			t.Errorf("the email doesn't say %s: %s\n%s", k, v, m.Text)
		}
	}
	b.get("/status").at("/result").get("/data").shows("Everything is deleted on 22 March 2027", "Companies contacted 10").hides("Cancel the run")
}

func TestCancelAndDelete(t *testing.T) {
	s := start(t, nil)
	b := s.signed("Zoe", false)
	s.begin(3, 0)
	s.answer(b.run().ID, results.Deleted)
	id, woken := b.run().ID, s.woken
	b.get("/data").shows("Cancel the run", "Companies contacted 1").press("Cancel my run", nil).at("/status").shows("Your run is cancelled", "One company was contacted before that.", "Your data is deleted on 3 February 2027").hides(planWhy, "Answers so far")
	if b.run().State != store.StateCancelled || s.woken == woken {
		t.Error("not cancelled, or the worker doesn't know")
	}
	b.get("/data").hides("Cancel the run").press("Delete everything", nil).at("/data/delete").shows("Please tick the box first")
	if r := b.run(); r.Deleting {
		t.Fatal("deleted without the box")
	}
	woken = s.woken
	b.press("Delete everything", map[string]string{"sure": "yes"}).at("/").shows("Everything about you is deleted.").get("/data").at("/")
	r, err := s.store.Run(t.Context(), id)
	if s.ok(err); !r.Deleting || r.Details.FirstName != "" || s.woken == woken {
		t.Errorf("not deleted: %+v", r)
	}
	if len(b.c.Jar.Cookies(&url.URL{Scheme: "http", Host: s.srv.Listener.Addr().String()})) != 0 {
		t.Error("the cookie is still there")
	}

	// a draft can be deleted too
	d := s.login("Yan").details("DE").get("/data").press("Delete everything", map[string]string{"sure": "yes"}).at("/").shows("Everything about you is deleted.")
	d.get("/details/name").at("/")
}

func TestDryRun(t *testing.T) {
	s := start(t, func(c *config.Config) { c.DryRun = true })
	b := s.browser().get("/").shows("Test run.")
	b.press("Log in", map[string]string{"token": s.token("Zoë")}).details("DE").press("Yes, send me the confirmation link", nil)
	b.at("/email").shows("In a real run, this email would go to z•••@p•••.example")
	m := regexp.MustCompile(`<a href="(http://127[^"]*/confirm/[A-Z2-7]+)">`).FindStringSubmatch(b.page)
	if m == nil {
		t.Fatalf("the link in the shown email doesn't work:\n%s", b.page)
	}
	b.get(m[1]).press("Yes, it's mine", nil).press("Continue", nil).press("Sign and start", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/status")
	s.begin(3, 0)
	id := b.run().ID
	s.ok(s.store.SimulateSending(t.Context(), id, []string{"b000", "b001", "b002"}))
	_, err := s.store.FinishSending(t.Context(), id)
	s.ok(err)
	s.complete(id)
	b.get("/").at("/result").shows("This was a test run. No company was contacted.", "would have written to 3 companies: European and worldwide companies 3 Company <0>", "Emails you would get", "Test run.").hides("No response")

	// The run stays a dry run after the operator turns on real emails.
	s.cfg.DryRun = false
	b.get("/result").shows("Test run.")
	s.browser().get("/").hides("Test run.")
}

// A form on another website can't do anything in somebody's name.
func TestOtherWebsites(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE")
	for _, h := range []http.Header{{"Sec-Fetch-Site": {"cross-site"}}, {"Sec-Fetch-Site": {"same-site"}}, {"Origin": {"https://evil.example"}}, {"Origin": {"null"}}} {
		b.head = h
		for _, p := range []string{"/data/delete", "/submit", "/logout", "/login"} {
			if b.do(http.MethodPost, p, url.Values{"sure": {"yes"}}); b.status != http.StatusForbidden || !strings.Contains(b.text, "This didn't come from Expunge") {
				t.Errorf("%s from %v gets %d", p, h, b.status)
			}
		}
	}
	b.head = http.Header{"Origin": {s.srv.URL}, "Sec-Fetch-Site": {"same-origin"}}
	b.get("/details/check").press("Yes, send me the confirmation link", nil).at("/email")
}

func TestHeadersAndCookie(t *testing.T) {
	s := start(t, func(c *config.Config) { c.BaseURL, _ = url.Parse("https://expunge.example.com/") })
	form := url.Values{"token": {s.token("Zoë")}}
	req := httptest.NewRequest(http.MethodPost, "https://expunge.example.com/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://expunge.example.com")
	req.Host = "backend:8080" // a proxy that doesn't pass on the name
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, req)
	cookie := w.Header().Get("Set-Cookie")
	if w.Code != http.StatusSeeOther || !regexp.MustCompile(`^__Host-expunge=[A-Z2-7]{52}; Path=/; Max-Age=86400; HttpOnly; Secure; SameSite=Lax$`).MatchString(cookie) {
		t.Errorf("%d, cookie: %s", w.Code, cookie)
	}
	for k, want := range map[string]string{
		"Strict-Transport-Security": "max-age=31536000", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "same-origin", "X-Robots-Tag": "noindex, nofollow",
		"Content-Security-Policy": "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s: %q", k, got)
		}
	}

	// The style sheet can be kept, as its address changes with its content.
	b := s.browser().get("/")
	css := attr(regexp.MustCompile(`<link rel="stylesheet"[^>]*>`).FindString(b.page), "href")
	res, err := b.c.Get(s.srv.URL + css)
	s.ok(err)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("%s: %s %v", css, res.Status, res.Header)
	}
	if b.get("/static/style.css"); b.status != http.StatusOK {
		t.Errorf("without a version: %d", b.status)
	}
	if b.get("/static/nothing.css"); b.status != http.StatusNotFound {
		t.Errorf("unknown file: %d", b.status)
	}
	if b.get("/healthz"); b.status != http.StatusOK || b.text != "ok" {
		t.Errorf("health: %d %s", b.status, b.text)
	}
}

// If something breaks, people get a readable page, and the log says where
// without a secret or anything about the person.
func TestFailure(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").press("Yes, send me the confirmation link", nil)
	link := s.link(b.run().ID)
	s.ok(s.store.Close())
	for _, p := range []string{link, s.srv.URL + "/data", s.srv.URL + "/healthz"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, p, nil)
		res, err := b.c.Do(req)
		s.ok(err)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: %s", p, res.Status)
		}
	}
	log := s.log.String()
	if !strings.Contains(log, `page="GET /confirm/{secret}"`) || !strings.Contains(log, `page="GET /data"`) {
		t.Errorf("the log doesn't say where:\n%s", log)
	}
	for _, p := range append([]string{link[strings.LastIndex(link, "/")+1:], "127.0.0.1"}, private...) {
		if strings.Contains(log, p) {
			t.Errorf("the log contains %q:\n%s", p, log)
		}
	}
}

func TestLinked(t *testing.T) {
	s := &Server{Config: &config.Config{}}
	s.Config.BaseURL, _ = url.Parse("https://expunge.example.com/")
	got := string(s.linked("Open https://expunge.example.com/confirm/ABC234. <b>Not</b> https://evil.example/x or https://expunge.example.com/\"onmouseover=x"))
	want := `Open <a href="https://expunge.example.com/confirm/ABC234">https://expunge.example.com/confirm/ABC234</a>. &lt;b&gt;Not&lt;/b&gt; https://evil.example/x or <a href="https://expunge.example.com/">https://expunge.example.com/</a>&#34;onmouseover=x`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestNumber(t *testing.T) {
	for n, want := range map[int]string{0: "0", 795: "795", 1000: "1,000", 1234567: "1,234,567"} {
		if got := number(n); got != want {
			t.Errorf("%d: %s", n, got)
		}
	}
}
