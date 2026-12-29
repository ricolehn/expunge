package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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

func TestFromLinkToStart(t *testing.T) {
	s := start(t, nil)
	b := s.browser().get("/").shows("Get your data deleted", "Open your personal link", "Olivia Operator", "Privacy notice", "about 215 to 260 of them").hides("My data", "test run")
	link := s.srv.URL + s.invite("Zoë")
	b.press("Open", map[string]string{"link": " " + link + " "}).at("/details")

	b.shows(everyone, planWhy, "Expunge never asks for ID documents, ID numbers or passwords", "about 215 to 260 companies")
	b.press("Continue", map[string]string{"first_name": "Zoë", "last_name": "Sørensen-Müller", "previous_names": "Zoë Maiden\n\nZoë Other", "country": "DE", "email": "zoe@private.example"}).at("/us")
	if s.woken != 0 || len(b.run().ID) == 0 || !b.run().SignedAt.IsZero() {
		t.Fatal("something happened before the signature")
	}
	b.shows(planUS, "For Germany, that's 231 companies, and 564 more in the US")
	if strings.Contains(b.page, "checked") {
		t.Error("the box about US companies isn't off")
	}
	b.press("Continue", map[string]string{"us": "yes"}).at("/sign").shows("795 companies", "This covers about 231 European and worldwide companies. US companies: yes, about 564 more.", "US companies are included", planWhy)
	b.get("/us").press("Continue", map[string]string{"us": ""}).at("/sign")
	b.shows("231 companies", "US companies: no.", "US companies are not included", "Zoë Sørensen-Müller", "Zoë Maiden", "Zoë Other", "Germany", "zoe@private.example")

	// go back and correct something
	b.get("/details").press("Continue", map[string]string{"phone": "+49 30 123 4567"}).at("/sign").shows("+49 30 123 4567", "name, email address, country, previous names and phone number")
	b.shows("Dear Example Company privacy team", "Under Article 17 of the General Data Protection Regulation", "Z••• S•••")

	b.press("Sign", nil).at("/sign").shows("Please tick the box if you agree.", "Please type your first and last name.")
	b.press("Sign", map[string]string{"agree": "yes", "name": "Zoë Miller"}).at("/sign").shows("This isn't the name you entered")
	if b.status != http.StatusUnprocessableEntity || !strings.Contains(b.page, "checked") || !strings.Contains(b.page, `value="Zoë Miller"`) {
		t.Error("what was entered is lost")
	}
	if !b.run().SignedAt.IsZero() || s.woken != 0 {
		t.Fatal("signed with the wrong name")
	}
	b.press("Sign", map[string]string{"name": " zoë  sørensen-MÜLLER "}).at("/email").shows("Check your inbox", "z•••@p•••.example", "48 hours")
	if s.woken != 1 || b.run().State != store.StateDraft {
		t.Error("nobody was told to send the link, or the run has started without it")
	}

	confirm := s.link(b.run().ID)
	b.get(confirm).shows("Was that you?", "z•••@p•••.example", "Nothing will happen")
	if !b.run().ConfirmedAt.IsZero() {
		t.Fatal("opening the link is enough, so a mail scanner confirms addresses")
	}
	b.press("Yes, that was me. Start now", nil).at("/status").shows("You are next", planWhy, "Around 20 February 2027, by email and here", "not included", "Your personal link", "You signed (done) 4 January 2027")
	if !strings.Contains(b.page, `value="`+link+`"`) {
		t.Error("the page doesn't show the personal link")
	}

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
		opens []string // besides /privacy
		make  func() *browser
	}{
		{"new", "/details", []string{"/details"}, func() *browser { return s.login("A") }},
		{"filled in", "/us", []string{"/details", "/us", "/data"}, func() *browser { return s.login("B").details("FR") }},
		{"US chosen", "/sign", []string{"/details", "/us", "/sign", "/data"}, func() *browser { return s.login("C").details("FR").choose(true) }},
		{"signed", "/email", []string{"/email", "/us", "/data"}, func() *browser { return s.login("D").details("FR").choose(true).sign() }},
		{"queued", "/status", []string{"/us", "/status", "/data"}, func() *browser { return s.signed("F", false) }},
		{"sending", "/status", []string{"/status", "/data"}, func() *browser { b := s.signed("G", true); s.beginOnly(b); return b }},
		{"waiting", "/status", []string{"/status", "/data"}, func() *browser {
			b := s.signed("H", true)
			s.beginOnly(b)
			s.answer(b.run().ID, results.Deleted, results.NoResponse)
			_, err := s.store.FinishSending(s.Context(), b.run().ID)
			s.ok(err)
			return b
		}},
		{"complete", "/status", []string{"/status", "/data"}, func() *browser {
			b := s.signed("I", true)
			s.beginOnly(b)
			s.answer(b.run().ID, results.Deleted, results.NoResponse)
			s.complete(b.run().ID)
			return b
		}},
		{"cancelled", "/status", []string{"/status", "/data"}, func() *browser {
			return s.signed("J", true).get("/data").press("Cancel my run", nil)
		}},
	}
	pages := []string{"/details", "/us", "/sign", "/email", "/status", "/result", "/data"}
	// Each of these would move the run on if the state allowed it.
	posts := []struct {
		path string
		form url.Values
		in   []string // where it's allowed
	}{
		{"/details", url.Values{"first_name": {"Other"}, "last_name": {"Name"}, "country": {"AT"}, "email": {"other@private.example"}}, []string{"new", "filled in", "US chosen"}},
		{"/us", nil, []string{"filled in", "US chosen", "signed"}}, // the last one leads to a new authorization
		{"/sign", url.Values{"agree": {"yes"}, "name": {"Zoë Sørensen-Müller"}, "us": {"yes"}}, []string{"US chosen", "queued"}},
		{"/email/resend", nil, []string{"signed"}},
		{"/email/change", url.Values{"email": {"other@private.example"}}, []string{"signed"}},
		{"/start-over", nil, []string{"filled in", "US chosen", "signed"}},
		{"/start-real", nil, nil},
		{"/data/cancel", nil, []string{"queued", "sending", "waiting"}},
	}
	for _, st := range stages {
		b := st.make()
		b.get("/").at(st.home).again().at(st.home)
		for _, p := range pages {
			want := st.home
			if slices.Contains(st.opens, p) {
				want = p
			}
			if b.get(p); b.path != want || b.status != http.StatusOK {
				t.Errorf("%s: %s leads to %s (%d), want %s", st.name, p, b.path, b.status, want)
			}
		}
		b.get("/privacy").at("/privacy").get("/result/").at("/result/")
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
		s.browser().get(p).at("/").shows("Please open your personal link again.")
	}
	for _, p := range append(posts, struct {
		path string
		form url.Values
		in   []string
	}{"/data/delete", url.Values{"sure": {"yes"}}, nil}) {
		s.browser().do(http.MethodPost, p.path, p.form).at("/").shows("Please open your personal link again.")
	}
	// With nothing entered, there is nothing to delete.
	s.login("K").do(http.MethodPost, "/data/delete", url.Values{"sure": {"yes"}}).at("/details")
	if s.log.String() != "" {
		t.Errorf("log: %s", s.log)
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
	return a.ID == b.ID && a.Details.FirstName == b.Details.FirstName && a.Details.Email == b.Details.Email && x.State == y.State && x.US == y.US && x.SubmittedAt.Equal(y.SubmittedAt) &&
		x.ConfirmedAt.Equal(y.ConfirmedAt) && x.SignedAt.Equal(y.SignedAt) && x.SignedName == y.SignedName && x.Authorization == y.Authorization && x.FinishedAt.Equal(y.FinishedAt)
}

// Once the form is signed, somebody who finds the link learns little.
func TestDetailsAreHidden(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").choose(false).shows("Zoë Sørensen-Müller", "23 April 1990")
	b.get("/data").shows("Zoë Sørensen-Müller", "Secret Street 1, 88131, Lindau, Bavaria")
	b.get("/sign").sign().hides(private...)
	b.get("/data").shows("Z••• S•••", "L•••", "••• 67", "Germany", "admin@operator.example", "signed on 4 January 2027").hides(private...)
	link := s.link(b.run().ID)
	b.get(link).hides(private...).press("Yes, that was me. Start now", nil).at("/status").hides(private...)
	b.get("/us").hides(private...).press("Continue", map[string]string{"us": "yes"}).at("/sign").hides(private...)
	s.begin(2, 0)
	b.get("/status").hides(private...)
	s.answer(b.run().ID, results.Rejected, results.Open)
	s.complete(b.run().ID)
	b.get("/status").at("/status").hides(private...).get("/data").hides(private...)
}

// A personal link works again and again, everywhere, until the admin replaces
// or stops it.
func TestPersonalLink(t *testing.T) {
	s := start(t, nil)
	tok, err := s.store.CreateToken(t.Context(), "Zoë")
	s.ok(err)
	link := "/t/" + tok.Link
	b := s.browser().get("/").press("Open", map[string]string{"link": "AAAAA-BBBBB"}).at("/login").shows("This link doesn't work.", "ask Olivia Operator for a new link")
	if b.status != http.StatusUnauthorized || strings.Contains(b.page, "AAAAA") {
		t.Errorf("status %d, or the typed link is shown again", b.status)
	}

	// Messengers open links to show a preview. That doesn't change anything.
	for range 3 {
		s.browser().get(link).at("/details")
	}
	if tok, err = s.store.Token(t.Context(), tok.ID); err != nil || tok.RunID != "" {
		t.Errorf("opening the link begins a run: %+v, %v", tok, err)
	}

	b.press("Open", map[string]string{"link": strings.ToLower(tok.Link)}).at("/details")
	b.press("Continue", map[string]string{"first_name": "Zoë", "last_name": "Q", "country": "FR", "email": "zoe@private.example"}).at("/us")
	phone := s.browser().get(link).at("/us")
	b.get("/data").press("Log out on this device", nil).at("/").shows("You are logged out on this device. Your personal link still works.").get("/us").at("/")
	phone.get("/us").at("/us")
	b.get(link).at("/us")

	// after a while, the link is needed again
	s.clock = s.clock.Add(store.SessionLife - time.Hour)
	b.get("/us").at("/us")
	s.clock = s.clock.Add(2 * time.Hour)
	b.get("/us").at("/").shows("Please open your personal link again.").get(link).at("/us")

	// somebody else's link in the same browser
	other := s.invite("Yan")
	b.get(other).at("/details").get(link).at("/us")

	fresh, err := s.store.ReplaceToken(t.Context(), tok.ID)
	s.ok(err)
	b.get("/us").at("/").get(link).shows("This link doesn't work.", "or you have got a newer one").get("/t/" + fresh.Link).at("/us")
	s.ok(s.store.RevokeToken(t.Context(), tok.ID))
	b.get("/us").at("/").get("/t/" + fresh.Link).shows("This link doesn't work.")

	// Guessing is stopped, but not for others.
	guess := s.browser().get("/")
	guess.head.Set("X-Forwarded-For", "192.0.2.9, 203.0.113.5")
	guess.head.Set("Sec-Fetch-Dest", "image") // another website can't use up somebody's attempts
	for range maxLinks {
		if guess.get("/t/WRONG"); guess.status != http.StatusForbidden {
			t.Fatalf("a link as a picture gets %d", guess.status)
		}
	}
	guess.head.Set("Sec-Fetch-Dest", "document")
	guess.get("/")
	for range maxLinks / 2 {
		guess.press("Open", map[string]string{"link": "WRONG"}).shows("This link doesn't work").get("/t/WRONG").shows("This link doesn't work").get("/")
	}
	if guess.press("Open", map[string]string{"link": other}).shows("Too many attempts"); guess.status != http.StatusTooManyRequests {
		t.Errorf("status %d", guess.status)
	}
	guess.head.Set("X-Forwarded-For", "198.51.100.7, 203.0.113.5") // only the proxy's own entry counts
	guess.get(other).shows("Too many attempts")
	s.browser().get(other).at("/details")
	s.clock = s.clock.Add(loginWindow)
	guess.get(other).at("/details")
}

func TestClient(t *testing.T) {
	for _, c := range []struct{ remote, header, via, addr string }{
		{"203.0.113.5:4711", "", "203.0.113.5", "203.0.113.5"},
		{"203.0.113.5:4711", "198.51.100.7", "203.0.113.5", "203.0.113.5"}, // not from a proxy
		{"172.18.0.1:4711", "198.51.100.7", "172.18.0.1", "198.51.100.7"},
		{"172.18.0.1:4711", "1.1.1.1, 198.51.100.7", "172.18.0.1", "198.51.100.7"},
		{"172.18.0.1:4711", "", "172.18.0.1", "172.18.0.1"},
		{"172.18.0.1:4711", "nonsense", "172.18.0.1", "172.18.0.1"},
		{"127.0.0.1:4711", "2001:db8:1:2:3:4:5:6", "127.0.0.1", "2001:db8:1::"},
		{"[::1]:4711", "::ffff:198.51.100.7", "::1", "198.51.100.7"},
		{"[2001:db8:1:2:ffff::1]:4711", "", "2001:db8:1::", "2001:db8:1::"},
		{"[fe80::1%eth0]:4711", "198.51.100.7", "fe80::1", "198.51.100.7"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/login", nil)
		if r.RemoteAddr = c.remote; c.header != "" {
			r.Header.Set("X-Forwarded-For", c.header)
		}
		if got := client(r); got != (origin{netip.MustParseAddr(c.via), netip.MustParseAddr(c.addr)}) {
			t.Errorf("%s with %q is %v, want %s through %s", c.remote, c.header, got, c.addr, c.via)
		}
	}
}

func TestLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter{each: 3, together: 5}
		from := func(via, addr string) origin { return origin{netip.MustParseAddr(via), netip.MustParseAddr(addr)} }
		tries := func(o origin, n int) (ok int) {
			for range n {
				if l.take(o, time.Now()) {
					ok++
				}
			}
			return ok
		}
		boss, stranger := from("172.18.0.1", "198.51.100.7"), from("172.18.0.1", "203.0.113.5")
		if n := tries(stranger, 9); n != 3 {
			t.Errorf("%d attempts from one address", n)
		}
		// Somebody at home who claims to be the admin doesn't lock the admin out.
		if n := tries(from("192.168.1.66", "198.51.100.7"), 9); n != 3 {
			t.Errorf("%d attempts with a made up address", n)
		}
		for range 9 { // good ones don't count
			if tries(boss, 1) != 1 {
				t.Fatal("the admin is locked out")
			}
			l.giveBack(boss)
		}
		// Many addresses together have a limit too, also made up ones.
		if n := tries(from("172.18.0.1", "203.0.113.6"), 1) + tries(from("172.18.0.1", "203.0.113.7"), 1) + tries(from("172.18.0.1", "203.0.113.8"), 1); n != 2 {
			t.Errorf("%d more attempts from everybody together", n)
		}
		// Neither good attempts nor refused ones leave an address behind.
		for _, o := range []origin{boss, from("172.18.0.1", "203.0.113.8")} {
			if l.seen[o] != nil {
				t.Errorf("%s is in memory without a reason", o.addr)
			}
		}
		time.Sleep(loginWindow - time.Second)
		if n := tries(stranger, 1); n != 0 {
			t.Error("the time is over too early")
		}
		time.Sleep(2 * time.Second)
		if synctest.Wait(); len(l.seen) != 0 {
			t.Errorf("addresses are still in memory: %v", l.seen)
		}
		if n := tries(stranger, 9); n != 3 {
			t.Errorf("%d attempts after a while", n)
		}
	})
}

// Wrong and hostile entries come back marked, unharmed and unexecuted.
func TestMistakesInTheForm(t *testing.T) {
	s := start(t, nil)
	const evil = `"><script>alert('x')</script>`
	b := s.login("Zoë").press("Continue", map[string]string{"first_name": evil, "last_name": "", "previous_names": "</textarea>" + evil, "country": "", "email": "nonsense"})
	b.at("/details").shows("Please check the marked fields.", "Please fill this in.", "Please choose your country.", "This is not a complete email address.")
	if b.status != http.StatusUnprocessableEntity || strings.Contains(b.page, "<script>alert") || strings.Contains(b.page, "</textarea>\"") {
		t.Errorf("status %d:\n%s", b.status, b.page)
	}
	if strings.Contains(b.page, `<details class="more" open>`) {
		t.Error("the optional fields are open, but nothing is wrong there")
	}
	b.press("Continue", map[string]string{"last_name": "Q", "country": "CH", "email": "zoe@private.example"}).at("/details").shows("Please choose your country.")
	if b.run().ID != "" {
		t.Error("wrong details are stored")
	}
	b.press("Continue", map[string]string{"country": "GB", "previous_names": "", "email": "OurExpunge+x@gmail.com", "other_emails": "fine@private.example\nalso nonsense", "phone": "call me", "birth_date": "1790-01-01"}).at("/details")
	b.shows("also nonsense: This is not", "Please enter only a phone number", "Please enter a date")
	if !strings.Contains(b.page, `<details class="more" open>`) || strings.Count(b.page, `class="error"`) != 4 {
		t.Errorf("the mistakes are hidden or not all marked:\n%s", b.page)
	}
	b.press("Continue", map[string]string{"email": "zoe@private.example", "other_emails": "", "phone": "", "birth_date": ""}).at("/us").get("/data").shows("alert('x')")
	if strings.Contains(b.page, "<script>alert") {
		t.Error("a name runs as a script")
	}
	if got := b.run().Details; got.FirstName != evil || got.Country != "GB" || got.Phone != "" {
		t.Errorf("stored %+v", got)
	}

	b.do(http.MethodPost, "/details", url.Values{"first_name": {strings.Repeat("x", 70_000)}})
	if b.status != http.StatusBadRequest || !strings.Contains(b.text, "This was too much") {
		t.Errorf("a huge form gets %d: %s", b.status, b.text)
	}
	if s.log.String() != "" {
		t.Errorf("log: %s", s.log)
	}
}

func TestEmailAddress(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").choose(false).sign()
	first := s.link(b.run().ID)
	b.press("Send a new link", nil).at("/email").shows("You can get one per minute")
	s.clock = s.clock.Add(2 * time.Minute)
	b.press("Send a new link", nil).at("/email").shows("A new link is on its way")
	second := s.link(b.run().ID)
	b.get(first).shows("This link doesn't work any more")
	if b.status != http.StatusGone {
		t.Errorf("an old link gets %d", b.status)
	}

	// A mistake can be corrected at once.
	b.get("/email").press("Change it and send a link", map[string]string{"email": "zoe.private.example"}).shows("This is not a complete email address.")
	if !strings.Contains(b.page, `<details class="quiet" open>`) {
		t.Error("the mistake is hidden in a closed box")
	}
	b.press("Change it and send a link", map[string]string{"email": "new@private.example"}).at("/email").shows("The address is changed", "n•••@p•••.example")
	b.get(second).shows("This link doesn't work any more")
	third := s.link(b.run().ID)

	// The email may be opened on another device. It says that all is done, but
	// doesn't log anybody in: with a mistyped address, that is a stranger.
	other := s.browser().get(third).shows("n•••@p•••.example").hides(private...).press("Yes, that was me. Start now", nil).shows("Your email address is confirmed", "open your personal link").hides(private...)
	other.hides(b.run().Link).get("/status").at("/").get(third).shows("Your email address is confirmed").get("/data").at("/")
	b.get("/email").at("/status").shows("You are next").get(third).at("/status")

	// After five links, a new address has to wait for its own, but it is kept.
	d := s.login("Xaver").details("DE").choose(false).sign()
	for i := range 4 {
		d.press("Change it and send a link", map[string]string{"email": fmt.Sprintf("wrong%d@typo.example", i)}).shows("The address is changed, and a link is on its way to it.")
	}
	d.press("Send a new link", nil).at("/email").shows("one per minute and five per day")
	d.press("Change it and send a link", map[string]string{"email": "right@other.example"}).at("/email").shows("r•••@o•••.example", "The address is changed. You can only get five links per day")
	if got := d.run().Details.Email; got != "right@other.example" {
		t.Errorf("the corrected address is lost: %s", got)
	}

	// two days later
	c := s.login("Yan").details("DE").choose(false).sign()
	late := s.link(c.run().ID)
	s.clock = s.clock.Add(48 * time.Hour)
	s.browser().get(late).shows("This link doesn't work any more")
	s.browser().get("/confirm/NONSENSE").shows("This link doesn't work any more")
}

func TestStartOver(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").choose(true).sign()
	link := s.link(b.run().ID)
	b.press("Empty the form and start over", nil).at("/details")
	if r := b.run(); r.Details.FirstName != "" || r.Details.Email != "" || r.US || !r.SignedAt.IsZero() || r.Authorization != "" {
		t.Errorf("not empty: %+v", r)
	}
	b.get(link).shows("This link doesn't work any more")
}

// Two runs for one address would write to every company twice.
func TestSameAddressTwice(t *testing.T) {
	s := start(t, nil)
	second := s.login("Second").details("DE").choose(false).sign()
	link := s.link(second.run().ID)
	s.login("First").details("DE").choose(false).sign().confirm()

	second.get(link).press("Yes, that was me. Start now", nil).shows("There is already a run for this email address")
	if r := second.run(); second.status != http.StatusConflict || r.State != store.StateDraft || !r.ConfirmedAt.IsZero() {
		t.Error("it went on anyway")
	}
	second.shows("You can use another email address: open your personal link and change it there.")
	second.again().at("/email").press("Change it and send a link", map[string]string{"email": "second@private.example"}).confirm().shows("You are next")
}

func TestQueueAndUSChoice(t *testing.T) {
	s := start(t, func(c *config.Config) { c.MaxActive = 1 })
	a := s.signed("Anna", false)
	s.begin(3, 0)
	s.clock = s.clock.Add(time.Minute)
	b := s.signed("Ben", true).shows("You are next", "one person at a time", "included")
	s.clock = s.clock.Add(time.Minute)
	c := s.signed("Cem", false).shows("You are in the queue", "2 is your place in the queue", "not included")

	// The choice can change while waiting, but only with a new signature.
	c.get("/us").shows("a change needs your signature again", "You keep your place").press("Continue", map[string]string{"us": ""}).at("/status") // nothing new
	c.get("/us").press("Continue", map[string]string{"us": "yes"}).at("/sign").shows("US companies: yes, about 564 more.", "Until you sign it, the old one stays.").hides("start over")
	c.press("Sign and save", nil).at("/sign").shows("US companies: yes, about 564 more.", "Please tick the box", "Please type your first and last name")
	if c.run().US || !strings.Contains(c.run().Authorization, "US companies: no.") {
		t.Error("the choice is stored without a signature")
	}
	c.press("Sign and save", map[string]string{"agree": "yes", "name": "zoë sørensen-müller"}).at("/status").shows("2 is your place in the queue")
	if r := c.run(); !r.US || !strings.Contains(r.Authorization, "US companies: yes, about 564 more.") || r.SignedName != "zoë sørensen-müller" {
		t.Errorf("stored: %+v", r)
	}
	c.get("/sign").at("/status")

	// Not once sending has started.
	if a.get("/status").shows("Your requests are on their way"); strings.Contains(a.page, `href="/us"`) {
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

// The choice can also change between the signature and the confirmation.
func TestUSChoiceBeforeConfirming(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").choose(false).sign()
	link := s.link(b.run().ID)
	b.get("/us").press("Continue", map[string]string{"us": "yes"}).at("/sign").press("Sign and save", map[string]string{"agree": "yes", "name": "Zoë Sørensen-Müller"}).at("/email")
	b.get(link).press("Yes, that was me. Start now", nil).at("/status").shows("US companies are included")
	if r := b.run(); !r.US || !strings.Contains(r.Authorization, "US companies: yes") {
		t.Errorf("stored: %+v", r)
	}
}

// Without the operator's offer, nobody sees the question.
func TestUSNotOffered(t *testing.T) {
	s := start(t, func(c *config.Config) { c.OfferUS = false })
	b := s.login("Zoë").details("FR").at("/sign").shows("US companies: no.").hides("/us", "US companies are not included")
	b.do(http.MethodPost, "/us", url.Values{"us": {"yes"}}).at("/sign")
	b.do(http.MethodPost, "/sign", url.Values{"us": {"yes"}, "agree": {"yes"}, "name": {"Zoë Sørensen-Müller"}}).at("/sign")
	if r := b.run(); r.US || !r.SignedAt.IsZero() {
		t.Errorf("US companies were added anyway: %+v", r)
	}
	b.sign()
	b.get("/privacy").hides("in the US")
}

var figure = regexp.MustCompile(`(?s)<tr><th scope="row">([^<]*)</th><td>([\d,]+)</td></tr>`)

// figures reads the numbers in the first table of a page.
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
	b.get("/status").shows("Is my data gone?", "Requests sent 0 of 10").hides("say your data is gone")
	all := []results.Group{results.Deleted, results.Deleted, results.NoData, results.Rejected, results.NoResponse, results.Skipped, results.Open, results.NotDelivered, results.Deleted, results.NoResponse}
	s.answer(b.run().ID, all[:4]...)
	b.get("/status").shows("3 of 4 companies say your data is gone so far", "They say your data is gone 3", "They said no 1", "No clear answer yet 0", "Requests sent 4 of 10", "The last one goes out around", planWhy)
	if got := b.figures(); got["Deleted"] != "2" || got["No data about you"] != "1" || got["Rejected"] != "1" || got["No response yet"] != "0" || len(got) != 7 {
		t.Errorf("figures while sending: %v", got)
	}

	s.ok(errors.Join(s.store.SetMeta(t.Context(), "paused_why", "the mail server at smtp.example is angry"), s.store.SetMetaTime(t.Context(), "paused_until", s.clock.Add(20*time.Hour))))
	b.get("/status").shows("Expunge has to take a break at the moment. It goes on by itself").hides("angry")
	s.ok(worker.Resume(t.Context(), s.store))
	b.get("/status").hides("take a break")

	s.answer(b.run().ID, all[4:]...)
	_, err := s.store.FinishSending(t.Context(), b.run().ID)
	s.ok(err)
	b.get("/status").shows("Now the companies have to answer", "Day 1 of 45", "Around 18 February 2027, by email and here", planWhy)
	s.clock = s.clock.Add(44*day + time.Hour)
	b.get("/status").shows("Day 45 of 45")
	s.clock = s.clock.Add(3 * day)
	b.get("/status").shows("Day 45 of 45")

	s.complete(b.run().ID)
	b.get("/").at("/status").shows("Your run is complete. These are your final results.", "4 of 10 companies say your data is gone", "They want something from you 1", "No clear answer 4", "is what the company told us",
		"On 22 March 2027, everything about you is deleted here.", "European and worldwide companies Brokers contacted 8 Deleted 2", "US companies Brokers contacted 2 Deleted 1", "Company <0>").hides("so far", "Why does this take")
	want := map[string]string{"Deleted": "3", "No data about you": "1", "Rejected": "1", "No response": "2", "Skipped, needed a manual step": "1", "Still open or unclear": "1", "Not delivered": "1"}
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
	b.get("/data").shows("Everything is deleted on 22 March 2027", "Companies contacted 10").hides("Cancel the run")
}

func TestCancelAndDelete(t *testing.T) {
	s := start(t, nil)
	b := s.signed("Zoe", false)
	s.begin(3, 0)
	s.answer(b.run().ID, results.Deleted)
	id, woken := b.run().ID, s.woken
	b.get("/data").shows("Cancel the run", "Companies contacted 1").press("Cancel my run", nil).at("/status").shows("Your run is cancelled", "One company was contacted before that.", "Everything about you is deleted here on 3 February 2027").hides(planWhy, "say your data is gone")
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

	// The link still works, and says so.
	b.again().at("/").shows("Expunge has forgotten you", "is being deleted from Expunge at this moment", "ask Olivia Operator for a new link").hides("Zoe", "My data")
	s.ok(s.store.PurgeDone(t.Context(), id))
	b.get("/").shows("was deleted from Expunge on 4 January 2027").get("/status").at("/").get("/data").at("/")
	b.do(http.MethodPost, "/details", url.Values{"first_name": {"Zoë"}, "last_name": {"Q"}, "country": {"FR"}, "email": {"zoe@private.example"}}).at("/").shows("Expunge has forgotten you")

	// a draft can be deleted too
	d := s.login("Yan").details("DE").get("/data").press("Delete everything", map[string]string{"sure": "yes"}).at("/").shows("Everything about you is deleted.")
	d.get("/details").at("/")
}

// A test run shows everything a real one would, and says so on every page.
func TestDryRun(t *testing.T) {
	s := start(t, func(c *config.Config) { c.DryRun = true })
	const never = "This is a test run. No emails are sent, neither to companies nor to you."
	b := s.browser().get("/").shows(never)
	b.home = s.invite("Zoë")
	b.again().shows(never).details("DE").choose(false).shows(never).sign()
	b.shows("One last tap", "In a real run, you would now get an email at z•••@p•••.example", never).hides("Start for real")
	mail := regexp.MustCompile(`href="(/mail/\d+)"`).FindStringSubmatch(b.page)
	if mail == nil {
		t.Fatalf("the email can't be opened:\n%s", b.page)
	}
	b.get(mail[1]).shows("Was that you?", "Confirm and start")
	link := regexp.MustCompile(`href="(http://127[^"]*/confirm/[A-Z2-7]+)"`).FindStringSubmatch(b.page)
	if link == nil {
		t.Fatalf("the link in the shown email doesn't work:\n%s", b.page)
	}
	s.browser().get(mail[1]).at("/") // only for the person
	b.get(link[1]).press("Yes, that was me. Start now", nil).at("/status").shows("You are next", never)

	s.begin(231, 0)
	id := b.run().ID
	var ids []string
	requests, err := s.store.Requests(t.Context(), id)
	s.ok(err)
	for _, q := range requests {
		ids = append(ids, q.BrokerID)
	}
	s.ok(s.store.SimulateSending(t.Context(), id, ids))
	_, err = s.store.FinishSending(t.Context(), id)
	s.ok(err)
	s.complete(id)
	const madeUp = "This is a test run. No company was contacted, and the answers are made up to show you what a real result looks like."
	b.get("/").at("/status").shows(madeUp, "Made up for this test run", "74 of 231 companies say your data is gone", "They want something from you 14", "They said no 8", "No clear answer 135", "Emails you would get").hides(never, "Start for real")
	if strings.Count(b.text, "This is a test run. No company") != 1 {
		t.Error("the page says it twice")
	}
	if b.figures()["Deleted"] != "38" || strings.Count(b.page, `href="`+s.srv.URL+`/example"`) != 14 {
		t.Errorf("figures: %v", b.figures())
	}
	b.get("/example").shows("This is only an example")
	b.do(http.MethodPost, "/start-real", nil).at("/status") // not while the admin only tests

	// The run stays a test run after the admin has switched on real requests,
	// but the person can start a real one with the same details.
	s.cfg.DryRun = false
	s.browser().get("/").hides("test run")
	b.get("/status").shows(madeUp, "Start for real").get("/data").shows("Companies in the test run 231", never)
	b.get("/status").press("Start for real", nil).at("/us").hides("test run")
	r := b.run()
	if r.ID == id || r.DryRun || r.State != store.StateDraft || !r.SignedAt.IsZero() || r.Details.LastName != "Sørensen-Müller" {
		t.Errorf("the real run: %+v", r)
	}
	b.choose(true).hides(private...).sign().shows("Check your inbox").hides("Open the email")
	if m, err := s.store.DueMail(t.Context()); err != nil || m.Kind != store.KindConfirm || m.To != "zoe@private.example" {
		t.Errorf("no real email goes out: %+v, %v", m, err)
	}
	b.confirm().hides("test run")
}

// Somebody who has signed a test run doesn't have to finish it first.
func TestStartForRealBeforeConfirming(t *testing.T) {
	s := start(t, func(c *config.Config) { c.DryRun, c.OfferUS = true, false })
	b := s.login("Zoë").details("DE").sign()
	s.cfg.DryRun = false
	b.get("/").at("/email").shows("One last tap").press("Start for real", nil).at("/sign").hides("test run").sign().shows("Check your inbox")
	if r := b.run(); r.DryRun {
		t.Error("it's still a test run")
	}
}

// Real runs stand still while the admin tests something.
func TestStandingStill(t *testing.T) {
	s := start(t, nil)
	b := s.signed("Zoe", false)
	s.begin(3, 0)
	s.cfg.DryRun = true
	b.get("/status").shows("Expunge has to take a break at the moment.").hides("test run")
}

// A form on another website can't do anything in somebody's name.
func TestOtherWebsites(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").choose(false)
	boss := s.admin()
	for _, h := range []http.Header{{"Sec-Fetch-Site": {"cross-site"}}, {"Sec-Fetch-Site": {"same-site"}}, {"Origin": {"https://evil.example"}}, {"Origin": {"null"}}} {
		b.head, boss.head = h, h
		for _, p := range []string{"/data/delete", "/sign", "/logout", "/login"} {
			if b.do(http.MethodPost, p, url.Values{"sure": {"yes"}}); b.status != http.StatusForbidden || !strings.Contains(b.text, "This didn't come from Expunge") {
				t.Errorf("%s from %v gets %d", p, h, b.status)
			}
		}
		for _, p := range []string{"/admin/invite", "/admin/setup", "/admin/login", "/admin/password", "/admin/emails/test"} {
			if boss.do(http.MethodPost, p, nil); boss.status != http.StatusForbidden || !strings.Contains(boss.text, "Open the dashboard") {
				t.Errorf("%s from %v gets %d", p, h, boss.status)
			}
		}
	}
	b.head = http.Header{"Origin": {s.srv.URL}, "Sec-Fetch-Site": {"same-origin"}}
	b.get("/sign").sign()
}

func TestHeadersAndCookies(t *testing.T) {
	s := start(t, func(c *config.Config) { c.BaseURL, _ = url.Parse("https://expunge.example.com/") })
	s.ok(s.store.OpenSetup(t.Context()))
	send := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://expunge.example.com"+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://expunge.example.com")
		req.Host = "backend:8080" // a proxy that doesn't pass on the name
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, req)
		return w
	}
	w := send("/login", url.Values{"link": {s.invite("Zoë")}})
	cookie := w.Header().Get("Set-Cookie")
	if w.Code != http.StatusSeeOther || !regexp.MustCompile(`^__Host-expunge=[A-Z2-7]{52}; Path=/; Max-Age=7776000; HttpOnly; Secure; SameSite=Lax$`).MatchString(cookie) {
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
	w = send("/admin/setup", url.Values{"password": {password}, "again": {password}})
	cookie = w.Header().Get("Set-Cookie")
	if w.Code != http.StatusSeeOther || !regexp.MustCompile(`^__Host-expunge-admin=[A-Z2-7]{52}; Path=/; Max-Age=2592000; HttpOnly; Secure; SameSite=Lax$`).MatchString(cookie) {
		t.Errorf("%d, the admin's cookie: %s", w.Code, cookie)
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

// Whoever opens the address in the home network instead of the real one
// learns where to go, because logging in can't work there.
func TestElsewhere(t *testing.T) {
	s := start(t, func(c *config.Config) { c.BaseURL, _ = url.Parse("https://expunge.example.com/") })
	page := func(path, host string, head http.Header) string {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
		for k, v := range head {
			req.Header[k] = v
		}
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, req)
		return readable(w.Body.String())
	}
	const note = "You have opened Expunge at an address where logging in doesn't work. Please use https://expunge.example.com/"
	for _, path := range []string{"/", "/admin"} {
		if got := page(path, "192.168.1.5:8480", nil); !strings.Contains(got, note+strings.TrimPrefix(path, "/")) {
			t.Errorf("%s in the home network:\n%s", path, got)
		}
		for _, got := range []string{page(path, "expunge.example.com", nil), page(path, "Expunge.Example.com:443", nil), page(path, "192.168.1.5:8480", http.Header{"X-Forwarded-For": {"198.51.100.7"}})} {
			if strings.Contains(got, "You have opened") {
				t.Errorf("%s at the right address:\n%s", path, got)
			}
		}
	}
}

// If something breaks, people get a readable page, and the log says where
// without a secret or anything about the person.
func TestFailure(t *testing.T) {
	s := start(t, nil)
	b := s.login("Zoë").details("DE").choose(false).sign()
	link := s.link(b.run().ID)
	s.ok(s.store.Close())
	for _, p := range []string{link, s.srv.URL + b.home, s.srv.URL + "/data", s.srv.URL + "/healthz"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, p, nil)
		res, err := b.c.Do(req)
		s.ok(err)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: %s", p, res.Status)
		}
	}
	log := s.log.String()
	if !strings.Contains(log, `page="GET /confirm/{secret}"`) || !strings.Contains(log, `page="GET /data"`) || !strings.Contains(log, `page="GET /t/{link}"`) {
		t.Errorf("the log doesn't say where:\n%s", log)
	}
	for _, p := range append([]string{link[strings.LastIndex(link, "/")+1:], strings.TrimPrefix(b.home, "/t/"), "127.0.0.1"}, private...) {
		if strings.Contains(log, p) {
			t.Errorf("the log contains %q:\n%s", p, log)
		}
	}
}

func TestWords(t *testing.T) {
	for n, want := range map[int]string{0: "0", 795: "795", 1000: "1,000", 1234567: "1,234,567"} {
		if got := number(n); got != want {
			t.Errorf("%d: %s", n, got)
		}
	}
	for in, want := range map[string]string{"the login failed": "The login failed.", "ärger.": "Ärger.", "Is it right?": "Is it right?"} {
		if got := sentence(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
