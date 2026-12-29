package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/record"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

// The password is chosen on the first visit, but only for a while after a
// start, and only once.
func TestFirstVisit(t *testing.T) {
	s := start(t, nil)
	s.browser().get("/admin").shows("Restart Expunge to go on", "within 30 minutes after a start")
	s.browser().do(http.MethodPost, "/admin/setup", url.Values{"password": {password}, "again": {password}}).at("/admin").shows("Restart Expunge to go on")

	s.ok(s.store.OpenSetup(t.Context()))
	late := s.browser().get("/admin").shows("Welcome to Expunge", "4 January 2027, 11:30 CET")
	b := s.browser().get("/admin")
	b.press("Save and open the dashboard", map[string]string{"password": "too short", "again": "too short"}).at("/admin/setup").shows("at least 10 characters")
	b.press("Save and open the dashboard", map[string]string{"password": password, "again": password + "!"}).at("/admin/setup").shows("The two passwords are different.")
	if exists, _, err := s.store.Admin(t.Context()); err != nil || exists || b.status != http.StatusUnprocessableEntity || strings.Contains(b.page, password) {
		t.Errorf("a bad password is stored or shown: %v, %v, %d", exists, err, b.status)
	}
	b.press("Save and open the dashboard", map[string]string{"password": password, "again": password}).at("/admin").shows("Dashboard", "Invite someone")

	// Somebody else who had the page open is too late.
	late.press("Save and open the dashboard", map[string]string{"password": "another password", "again": "another password"}).at("/admin").shows("Log in as admin")
	late.press("Log in", map[string]string{"password": "another password"}).at("/admin/login").shows("This password is wrong.")

	// The admin learns about it, in case it was somebody else.
	m, err := s.store.DueMail(t.Context())
	if err != nil || m.To != "admin@operator.example" || !strings.Contains(m.Subject, "password") || !strings.Contains(m.Text, "expunge admin reset") {
		t.Errorf("the admin gets %+v, %v", m, err)
	}
	if strings.Contains(s.log.String(), password) || strings.Contains(s.log.String(), "another") {
		t.Errorf("a password is in the log:\n%s", s.log)
	}
}

func TestAdminLogin(t *testing.T) {
	s := start(t, nil)
	b := s.admin()
	b.press("Log out", nil).at("/admin").shows("You are logged out.", "Log in as admin", "docker exec expunge expunge admin reset")
	b.get("/admin/emails").at("/admin").shows("Log in as admin")
	b.press("Log in", map[string]string{"password": password + " "}).at("/admin/login").shows("This password is wrong.")
	if b.status != http.StatusUnauthorized || strings.Contains(b.page, password) {
		t.Errorf("status %d, or the typed password is shown again", b.status)
	}
	b.press("Log in", map[string]string{"password": password}).at("/admin").shows("Dashboard")

	// The login lasts for a while.
	s.clock = s.clock.Add(store.AdminLife - time.Hour)
	b.get("/admin").shows("Dashboard")
	s.clock = s.clock.Add(2 * time.Hour)
	b.get("/admin").shows("Log in as admin").press("Log in", map[string]string{"password": password}).shows("Dashboard")

	// Guessing is stopped, but not for others.
	guess := s.browser().get("/admin")
	guess.head.Set("X-Forwarded-For", "203.0.113.5")
	for range maxPasswords {
		guess.press("Log in", map[string]string{"password": "a wrong guess"}).shows("This password is wrong.")
	}
	if guess.press("Log in", map[string]string{"password": password}).shows("Too many attempts"); guess.status != http.StatusTooManyRequests {
		t.Errorf("status %d", guess.status)
	}
	s.browser().get("/admin").press("Log in", map[string]string{"password": password}).shows("Dashboard")
	s.browser().get(s.invite("Zoë")).at("/details") // people aren't affected
	s.clock = s.clock.Add(loginWindow)

	// Many guesses at the same moment don't get past the limit.
	var wg sync.WaitGroup
	var checked, refused atomic.Int32
	for range 4 * maxPasswords {
		many := s.browser()
		many.head.Set("X-Forwarded-For", "203.0.113.6")
		wg.Go(func() {
			switch many.do(http.MethodPost, "/admin/login", url.Values{"password": {"a wrong guess"}}).status {
			case http.StatusUnauthorized:
				checked.Add(1)
			case http.StatusTooManyRequests:
				refused.Add(1)
			}
		})
	}
	if wg.Wait(); checked.Load() != maxPasswords || refused.Load() != 3*maxPasswords {
		t.Errorf("%d guesses at once are checked and %d refused", checked.Load(), refused.Load())
	}
	guess.press("Log in", map[string]string{"password": password}).shows("Dashboard")

	// A new password logs everybody else out.
	b.get("/admin/password").press("Change the password", map[string]string{"old": "a wrong one", "password": "a new password", "again": "a new password"}).at("/admin/password").shows("Your old password is wrong.")
	b.press("Change the password", map[string]string{"old": password, "password": "short", "again": "short"}).shows("at least 10 characters")
	guess.get("/admin").shows("Dashboard")
	b.press("Change the password", map[string]string{"old": password, "password": "a new password", "again": "a new password"}).at("/admin").shows("Dashboard", "Your password is changed. You are logged out everywhere else.")
	guess.get("/admin").shows("Log in as admin").press("Log in", map[string]string{"password": password}).shows("This password is wrong.").press("Log in", map[string]string{"password": "a new password"}).shows("Dashboard")

	// The admin gets an email every time, also twice a day.
	b.get("/admin/password").press("Change the password", map[string]string{"old": "a new password", "password": "a third password", "again": "a third password"}).at("/admin")
	var subjects []string
	for {
		m, err := s.store.DueMail(t.Context())
		if err != nil {
			break
		}
		subjects = append(subjects, m.Subject)
		s.ok(s.store.MailSent(t.Context(), m.ID))
	}
	if got, want := strings.Join(subjects, ", "), "Expunge: the admin password is set, Expunge: the admin password is changed, Expunge: the admin password is changed"; got != want {
		t.Errorf("the admin gets %s", got)
	}
}

// Nothing of the dashboard is open to anybody else, also not to people with a
// personal link.
func TestAdminOnly(t *testing.T) {
	s := start(t, nil)
	s.admin()
	person := s.signed("Zoe", false)
	tokens, err := s.store.Tokens(t.Context())
	s.ok(err)
	id := tokens[0].ID
	before := person.run()
	for _, b := range []*browser{s.browser(), person} {
		for _, p := range []string{"/admin", "/admin/password", "/admin/emails", "/admin/emails/1", "/admin/people/" + id} {
			b.get(p).at("/admin").shows("Log in as admin").hides("Zoe", id)
		}
		for _, p := range []string{"/admin/password", "/admin/invite", "/admin/emails/test", "/admin/resume", "/admin/seen", "/admin/people/" + id + "/link", "/admin/people/" + id + "/stop-link",
			"/admin/people/" + id + "/cancel", "/admin/people/" + id + "/delete", "/admin/people/" + id + "/export"} {
			b.do(http.MethodPost, p, url.Values{"sure": {"yes"}, "old": {password}, "password": {password}, "again": {password}, "name": {"Eve"}}).at("/admin").shows("Log in as admin")
		}
	}
	after, err := s.store.Tokens(t.Context())
	if s.ok(err); len(after) != 1 || after[0] != tokens[0] || !same(before, person.get("/").run()) || s.tested != 0 {
		t.Errorf("somebody else changed something: %+v", after)
	}
	// And the admin isn't logged in as anybody.
	s.browser().get("/admin").press("Log in", map[string]string{"password": password}).get("/data").at("/").shows("Please open your personal link again.")
}

func TestInvite(t *testing.T) {
	s := start(t, nil)
	b := s.admin().shows("Nobody yet. Create a link above", "Real requests are on")
	b.press("Create a link", map[string]string{"name": "  Zoë \t <b>Q</b> "}).shows("The link is ready.", "Zoë <b>Q</b>", "Hasn't entered anything yet", "Invited 4 January 2027")
	if strings.Contains(b.page, "<b>Q") {
		t.Error("the name is part of the page")
	}
	link := attr(regexp.MustCompile(`<input type="text" readonly[^>]*>`).FindString(b.page), "value")
	mailto := attr(regexp.MustCompile(`<a [^>]*href="mailto:\?[^>]*>`).FindString(b.page), "href")
	u, err := url.Parse(mailto)
	s.ok(err)
	if body, _ := url.PathUnescape(u.RawQuery); !strings.HasPrefix(link, s.srv.URL+"/t/") || !strings.Contains(body, link) {
		t.Errorf("link %q, email %q", link, mailto)
	}
	page := b.path
	zoe := s.browser().get(link).at("/details")
	b.get("/admin").shows("Zoë <b>Q</b> Hasn't entered anything yet")

	// A new link replaces the old one.
	b.get(page).press("Make a new link", nil).at(page).shows("This is the new link. The old one doesn't work any more.")
	fresh := attr(regexp.MustCompile(`<input type="text" readonly[^>]*>`).FindString(b.page), "value")
	zoe.get("/details").at("/").get(link).shows("This link doesn't work.").get(fresh).at("/details")
	b.press("Stop the link", nil).at(page).shows("The link doesn't work any more.", "The link is stopped").hides(fresh, "Send by email")
	zoe.get(fresh).shows("This link doesn't work.")
	b.press("Make a new link", nil).shows("This is the new link.").press("Remove the invitation", nil).at("/admin").shows("The invitation is removed", "Nobody yet.")
	b.get(page).at("/admin").do(http.MethodPost, page+"/link", nil).at("/admin")

	// A name can be very long or missing.
	b.press("Create a link", map[string]string{"name": strings.Repeat("ö", 200)}).shows(strings.Repeat("ö", longestLabel) + " Hasn't").hides(strings.Repeat("ö", longestLabel+1))
	b.do(http.MethodPost, "/admin/invite", nil).shows("Without a name")
}

// The admin sees how far somebody is, but nothing they have entered, except
// in the export.
func TestPeople(t *testing.T) {
	s := start(t, nil)
	b := s.admin()
	hidden := append([]string{"zoe@", "Z•••"}, private[1:]...)
	b.press("Create a link", map[string]string{"name": "Zoë"})
	page, link := b.path, attr(regexp.MustCompile(`<input type="text" readonly[^>]*>`).FindString(b.page), "value")
	look := func(texts ...string) {
		t.Helper()
		b.get("/admin").shows("Zoë " + texts[0]).hides(hidden...).get(page).shows(texts...).hides(hidden...)
	}
	z := s.browser().get(link).details("DE")
	look("Has to sign")
	z.choose(true)
	look("Has to sign")
	z.sign()
	look("Has to confirm the email address", "Signed 4 January 2027")
	z.confirm()
	look("Number 1 in the queue", "Email address confirmed 4 January 2027")
	s.begin(8, 2)
	look("Sending", "Requests sent 0 of 10")
	s.answer(z.run().ID, results.Deleted, results.NoData, results.Rejected, results.Skipped)
	look("Sending", "2 of 4 companies say the data is gone so far", "They want something from the person 1", "Requests sent 4 of 10")
	b.get("/admin").shows("2 of 4 say the data is gone")
	s.answer(z.run().ID, results.NoResponse, results.NoResponse, results.Open, results.NotDelivered, results.Deleted, results.Deleted)
	_, err := s.store.FinishSending(t.Context(), z.run().ID)
	s.ok(err)
	look("Waiting for answers", "Day 1 of 45", "4 of 10 companies")

	// a copy for somebody who asks for their data
	b.press("Download the file", map[string]string{"password": "a wrong one"}).at(page + "/export").shows("This password is wrong, so nothing was exported.").hides(hidden...)
	if b.status != http.StatusUnauthorized {
		t.Errorf("status %d", b.status)
	}
	b.press("Download the file", map[string]string{"password": password}).at(page + "/export")
	var copied record.Record
	if err := json.Unmarshal([]byte(b.page), &copied); err != nil {
		t.Fatalf("%v:\n%s", err, b.page)
	}
	if copied.Label != "Zoë" || copied.Details.Street != "Secret Street 1" || copied.Details.BirthDate != "1990-04-23" || copied.Authorization == nil || copied.Authorization.Name != "Zoë Sørensen-Müller" ||
		len(copied.Requests) != 10 || copied.Requests[0].Result != "Deleted" || copied.Requests[0].Company != "Company <0>" || copied.Requests[3].URL == "" || copied.Confirmed == nil || copied.Finished != nil {
		t.Errorf("exported: %s", b.page)
	}

	woken := s.woken
	b.get(page).press("Cancel the run", nil).at(page).shows("The run is cancelled. Nothing more is sent.", "Cancelled on 4 January 2027", "Everything is deleted 3 February 2027")
	if z.run().State != store.StateCancelled || s.woken == woken {
		t.Error("not cancelled, or the worker doesn't know")
	}
	b.do(http.MethodPost, page+"/cancel", nil).at("/admin") // too late
	b.get(page).press("Delete everything", nil).at(page + "/delete").shows("Please tick the box first.")
	if z.run().Deleting {
		t.Fatal("deleted without the box")
	}
	b.press("Delete everything", map[string]string{"sure": "yes"}).at("/admin").shows("Everything about this person is deleted.", "Nobody yet.").hides("Zoë")
	s.browser().get(link).shows("Expunge has forgotten you")
	if strings.Contains(s.log.String(), "Sørensen") || strings.Contains(s.log.String(), "Zoë") {
		t.Errorf("log:\n%s", s.log)
	}
}

func TestGuessingAtTheExport(t *testing.T) {
	s := start(t, nil)
	b := s.admin()
	s.signed("Zoe", false)
	tokens, err := s.store.Tokens(t.Context())
	s.ok(err)
	page := "/admin/people/" + tokens[0].ID
	for range maxPasswords {
		b.get(page).press("Download the file", map[string]string{"password": "a wrong one"}).shows("This password is wrong")
	}
	if b.get(page).press("Download the file", map[string]string{"password": password}).shows("Too many attempts").hides("Secret Street"); b.status != http.StatusTooManyRequests {
		t.Errorf("status %d", b.status)
	}
}

// Until everything is ready, the dashboard shows the way to real requests.
func TestWayToRealRequests(t *testing.T) {
	s := start(t, func(c *config.Config) { c.DryRun, c.OperatorName, c.DailyTotal = true, "", 0 })
	b := s.admin()
	b.shows("Test mode", "The way to real requests", "EXPUNGE_OPERATOR_NAME", "EXPUNGE_GMAIL_APP_PASSWORD", "Test the emails", "EXPUNGE_DRY_RUN", "0 of 50", "It rises every week after the first real request, up to 400.")
	b.get("/admin/emails").shows("The app password is missing.", "ourexpunge@gmail.com", "admin@operator.example").hides("Send all test emails")
	if _, err := s.store.DueMail(t.Context()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a test run writes an email: %v", err)
	}

	s.cfg.OperatorName, s.cfg.Mail.Password = "Olivia", "sixteen letters!"
	b.get("/admin/emails").hides("app password is missing").press("Send all test emails", nil).at("/admin/emails")
	if s.tested != 1 {
		t.Error("the test hasn't started")
	}
	done := func(steps ...string) {
		t.Helper()
		doc, err := json.Marshal(map[string]any{"began": s.clock, "ended": s.clock, "to": "admin@operator.example", "steps": []map[string]any{{"name": "Log in to send emails", "done": steps[0] == "", "error": steps[0]}}})
		s.ok(err)
		s.ok(s.store.SetMeta(t.Context(), "mail_test", string(doc)))
	}
	done("smtp.gmail.com refuses the login")
	b.get("/admin/emails").shows("Something doesn't work.", "Smtp.gmail.com refuses the login.", "Test again")
	b.get("/admin").shows("The way to real requests", "Test the emails")
	done("")
	b.get("/admin/emails").shows("Everything works.", "there should be 6 emails").get("/admin").shows("Everything is ready for real requests").hides("Test the emails", "EXPUNGE_OPERATOR_NAME")

	// a test run and a real one side by side
	test := s.signed("Tina", false)
	b.get("/admin").shows("Tina Test Number 1 in the queue")
	s.cfg.DryRun = false
	real := s.signed("Rita", false)
	b.get("/admin").shows("Real requests are on", "Email test passed", "Answers last read not yet").hides("Test mode", "The way to real requests")
	s.cfg.DryRun = true
	b.get("/admin").shows("Test mode is on, so one real run stands still.")
	if !test.run().DryRun || real.run().DryRun {
		t.Error("a run has changed its kind")
	}
}

func TestDashboardNotices(t *testing.T) {
	s := start(t, nil)
	b := s.admin().hides("paused", "doesn't work at the moment", "All personal links are new")
	s.ok(errors.Join(s.store.SetMeta(t.Context(), "paused_why", "Google doesn't take more emails today"), s.store.SetMetaTime(t.Context(), "paused_until", s.clock.Add(20*time.Hour)),
		s.store.SetMeta(t.Context(), store.MetaNewSecret, "yes")))
	b.get("/admin").shows("Sending is paused until 5 January 2027, 07:00 CET. The reason: Google doesn't take more emails today.", "All personal links are new.")
	b.press("I've done that", nil).at("/admin").hides("All personal links are new.").press("Continue now", nil).at("/admin").shows("Expunge goes on sending.").hides("Sending is paused")
	if until, _, err := worker.Paused(t.Context(), s.store); err != nil || !until.IsZero() || s.woken == 0 {
		t.Errorf("still paused until %v, %v", until, err)
	}

	z := s.signed("Zoe", true)
	s.begin(8, 2)
	for _, test := range []bool{true, false} { // also in test mode, where a deletion may still need the mailbox
		s.cfg.DryRun = test
		s.ok(s.store.SetMeta(t.Context(), "trouble", "deleting a person's data: the mailbox refused the login\npreparing the requests for run "+z.run().ID+": no space left on device"))
		b.get("/admin").shows("Deleting a person's data: the mailbox refused the login", "Preparing the requests for the run of Zoe: no space left on device")
		s.ok(s.store.SetMeta(t.Context(), "trouble", ""))
		b.get("/admin").hides("refused the login", "no space left")
	}
	s.answer(z.run().ID, results.Deleted, results.NoData, results.Rejected, results.Skipped, results.NoResponse, results.NoResponse, results.Open, results.NotDelivered, results.Deleted, results.Deleted)
	s.complete(z.run().ID)
	b.get("/admin").shows("Finished on 4 January 2027", "4 of 10 say the data is gone", "Finished runs 1", "Brokers contacted 10", "Deleted 3", "10 of 400", "stays at 400, because EXPUNGE_DAILY_TOTAL is set")
}

// Every email can be looked at, safely.
func TestEmailPreviews(t *testing.T) {
	s := start(t, nil)
	b := s.admin().get("/admin/emails")
	links := regexp.MustCompile(`href="(/admin/emails/\d+)"`).FindAllStringSubmatch(b.page, -1)
	if len(links) != 6 {
		t.Fatalf("%d previews", len(links))
	}
	for _, l := range links {
		if b.get(l[1]).at(l[1]).shows("Example "); b.status != http.StatusOK || strings.Contains(b.page, "<script") {
			t.Errorf("%s: %d", l[1], b.status)
		}
	}
	for _, p := range []string{"/admin/emails/0", "/admin/emails/7", "/admin/emails/x"} {
		b.get(p).at("/admin/emails")
	}
	res, err := b.c.Get(s.srv.URL + "/admin/emails/1")
	s.ok(err)
	_ = res.Body.Close()
	if got := res.Header.Get("Content-Security-Policy"); got != "default-src 'none'; style-src 'unsafe-inline'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'" {
		t.Errorf("an email may do too much: %s", got)
	}
}
