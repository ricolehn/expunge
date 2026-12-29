package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	path2 "path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

// TestMain also plays the program itself, so that a test can start it as a
// process of its own.
func TestMain(m *testing.M) {
	if os.Getenv("EXPUNGE_TEST_PROGRAM") != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func settings(t *testing.T) map[string]string {
	return map[string]string{
		"EXPUNGE_BASE_URL": "https://expunge.example.com", "EXPUNGE_SECRET": "0123456789abcdef0123456789abcdef", "EXPUNGE_ADMIN_EMAIL": "admin@operator.example",
		"EXPUNGE_OPERATOR_NAME": "Olivia Operator", "EXPUNGE_GMAIL_ADDRESS": "ourexpunge@gmail.test", "EXPUNGE_DATA_DIR": t.TempDir(), "EXPUNGE_DELISTD": "/nowhere/delistd",
	}
}

// expunge runs a command inside the test and returns what it prints.
func expunge(t *testing.T, env map[string]string, in string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := program{in: strings.NewReader(in), out: &out, log: io.Discard, env: func(k string) string { return env[k] }}.run(t.Context(), args)
	return out.String(), err
}

func must(t *testing.T, env map[string]string, args ...string) string {
	t.Helper()
	out, err := expunge(t, env, "", args...)
	if err != nil {
		t.Fatalf("expunge %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func refused(t *testing.T, env map[string]string, why string, args ...string) {
	t.Helper()
	if out, err := expunge(t, env, "", args...); err == nil || !strings.Contains(err.Error(), why) {
		t.Errorf("expunge %s: %v, want %q; it printed %q", strings.Join(args, " "), err, why, out)
	}
}

func shows(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !regexp.MustCompile(w).MatchString(out) {
			t.Errorf("%q is missing in:\n%s", w, out)
		}
	}
}

func TestUsage(t *testing.T) {
	env := settings(t)
	shows(t, must(t, env, "help"), `token create --label "Alice"`, "run delete <run id>", "admin reset")
	shows(t, must(t, env, "version"), "^expunge dev, with the companies of Delistd v")
	refused(t, env, `there is no command "nonsense"`, "nonsense")
	refused(t, env, `there is no command "token nonsense"`, "token", "nonsense")
	refused(t, env, `there is no command "token"`, "token")
	refused(t, env, `there is no command "admin"`, "admin")
	refused(t, env, `token create --label "Alice"`, "token", "create")
	refused(t, env, `token create --label "Alice"`, "token", "create", "--label", " ")
	refused(t, env, `token create --label "Alice"`, "token", "create", "Alice")
	refused(t, env, "needs one token ID", "token", "revoke")
	refused(t, env, "needs one run ID", "run", "delete", "a", "b")
	delete(env, "EXPUNGE_SECRET")
	delete(env, "EXPUNGE_BASE_URL")
	refused(t, env, "EXPUNGE_BASE_URL: is not set\nEXPUNGE_SECRET: must be", "status")
}

// fill brings a run up to the queue, as the website does.
func fill(t *testing.T, s *store.Store, link string) *store.Run {
	t.Helper()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	session, err := s.Login(ctx, link)
	ok(err)
	r, err := s.Session(ctx, session)
	ok(err)
	ok(s.SaveDetails(ctx, r.Token, person.Details{FirstName: "Zoë", LastName: "Test-Surname", Country: "DE", Email: "zoe@private.example", Phone: "+49 30 1234567"}, true))
	r, err = s.Session(ctx, session)
	ok(err)
	var secret string
	ok(s.Sign(ctx, r.ID, "Zoë Test-Surname", "I authorize.", false, true, func(_ *store.Run, x string) store.Message {
		secret = x
		return store.Message{Subject: "x", Text: "x", HTML: "x"}
	}))
	r, err = s.ConfirmEmail(ctx, secret)
	ok(err)
	return r
}

// personal finds a personal link and the ID in the output of a command.
var (
	personalLink = regexp.MustCompile(`https?://\S+/t/([A-Z2-7]+)`)
	personalID   = regexp.MustCompile(`ID for other commands is (\w+)\.`)
)

func TestCommands(t *testing.T) {
	env := settings(t)
	shows(t, must(t, env, "status"), "dry run, nothing is sent", "Sending: +not paused", "0 of 50", "There are no runs")

	out := must(t, env, "token", "create", "--label", "Zoë")
	shows(t, out, "The personal link for Zoë:", `https://expunge\.example\.com/t/[A-Z2-7]{26}\n`, "It always works", "private channel")
	link := personalLink.FindStringSubmatch(out)[1]
	id := personalID.FindStringSubmatch(out)[1]
	other := personalID.FindStringSubmatch(must(t, env, "token", "create", "-label=Yan"))[1]
	shows(t, must(t, env, "token", "list"), id+` +Zoë +new +\S+ +- +- +https://expunge\.example\.com/t/`+link, other+` +Yan +new`)

	s, err := store.Open(filepath.Join(env["EXPUNGE_DATA_DIR"], "expunge.db"), []byte(env["EXPUNGE_SECRET"]))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r := fill(t, s, link)
	if _, err := s.Promote(t.Context(), 2, true, func(*store.Run) []brokers.Broker {
		return []brokers.Broker{{ID: "one", Name: "One & Sons", Email: "a@one.example", Website: "https://one.example", Region: "eu"}, {ID: "two", Name: "Two", Email: "a@two.example", Region: "eu"}}
	}, func(*store.Run, string) store.Message { return store.Message{Subject: "x", Text: "x", HTML: "x"} }); err != nil {
		t.Fatal(err)
	}
	if err := s.SimulateSending(t.Context(), r.ID, []string{"one"}); err != nil {
		t.Fatal(err)
	}
	shows(t, must(t, env, "status"), r.ID+` +Zoë +sending \(dry run\) +1 of 2 +\d{4}-\d\d-\d\d +-`)
	shows(t, must(t, env, "token", "list"), id+` +Zoë +used +\S+ +`+r.ID+` +sending +https`)

	// a copy of the data for the person
	var copied struct {
		Label         string         `json:"link_label"`
		Details       person.Details `json:"details"`
		Authorization struct {
			Text string `json:"text"`
			Name string `json:"signed_name"`
		} `json:"authorization"`
		Requests []struct{ Company, Website, Result string } `json:"requests"`
		Emails   string                                      `json:"emails"`
	}
	doc := must(t, env, "run", "export", r.ID)
	if err := json.Unmarshal([]byte(doc), &copied); err != nil {
		t.Fatal(err)
	}
	if copied.Label != "Zoë" || copied.Details.LastName != "Test-Surname" || copied.Details.Phone != "+49 30 1234567" || copied.Authorization.Name != "Zoë Test-Surname" || copied.Authorization.Text != "I authorize." ||
		len(copied.Requests) != 2 || copied.Requests[0].Company != "One & Sons" || !strings.Contains(copied.Requests[0].Result, "test run") || !strings.Contains(copied.Requests[1].Result, "test run") || !strings.Contains(copied.Emails, "Expunge/"+r.Tag) {
		t.Errorf("copy: %s", doc)
	}

	// a link got into the wrong hands
	out = must(t, env, "token", "replace", id)
	fresh := personalLink.FindStringSubmatch(out)[1]
	if shows(t, out, "The old link has stopped working", "The personal link for Zoë"); fresh == link {
		t.Errorf("replaced with:\n%s", out)
	}
	if _, err := s.Login(t.Context(), link); err == nil {
		t.Error("the old link still works")
	}
	session, err := s.Login(t.Context(), fresh)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.Session(t.Context(), session); err != nil || again.ID != r.ID {
		t.Errorf("the new link leads to %v, %v", again, err)
	}

	shows(t, must(t, env, "token", "revoke", id), "This link doesn't work any more", "The run goes on. To stop it: expunge run cancel "+r.ID)
	if list := must(t, env, "token", "list"); strings.Contains(list, fresh) {
		t.Errorf("a link that doesn't work is in the list:\n%s", list)
	}
	if out := must(t, env, "token", "revoke", other); strings.Contains(out, "run") {
		t.Errorf("there is no run: %s", out)
	}
	refused(t, env, `there is no token "abc"`, "token", "revoke", "abc")
	refused(t, env, `there is no token "abc"`, "token", "replace", "abc")

	for _, c := range []string{"export", "cancel", "delete"} {
		refused(t, env, `there is no run "abc"`, "run", c, "abc")
	}
	shows(t, must(t, env, "run", "cancel", r.ID), "The run is cancelled")
	refused(t, env, "nothing to stop", "run", "cancel", r.ID)
	refused(t, env, "nothing was deleted", "run", "delete", r.ID)
	if out, err := expunge(t, env, "yes\n", "run", "delete", r.ID); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	refused(t, env, "already deleted", "run", "delete", r.ID)
	if out := must(t, env, "run", "export", r.ID); strings.Contains(out, "Surname") || strings.Contains(out, "private.example") {
		t.Errorf("there is still something:\n%s", out)
	}

	if err := s.SetMetaTime(t.Context(), "paused_until", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(t.Context(), "paused_why", "of a test"); err != nil {
		t.Fatal(err)
	}
	shows(t, must(t, env, "status"), "Sending: +paused until .* UTC, because of a test", "expunge resume", "being deleted")
	must(t, env, "resume")
	shows(t, must(t, env, "status"), "Sending: +not paused")
}

// real is the program as a process, connected to a fake mail account and the
// real Delistd.
type real struct {
	*testing.T
	env []string
	url string
	g   *testmail.Gmail
	cmd *exec.Cmd
	mu  sync.Mutex
	log bytes.Buffer
}

func (p *real) Write(b []byte) (int, error) { p.mu.Lock(); defer p.mu.Unlock(); return p.log.Write(b) }
func (p *real) logged() string              { p.mu.Lock(); defer p.mu.Unlock(); return p.log.String() }

func process(t *testing.T) (*real, map[string]string) {
	bin, g := testmail.Delistd(t), testmail.New(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	env := settings(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, g.CAPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"EXPUNGE_BASE_URL": "http://" + addr, "EXPUNGE_LISTEN": addr, "EXPUNGE_DELISTD": bin, "EXPUNGE_DRY_RUN": "false",
		"EXPUNGE_GMAIL_ADDRESS": g.Address, "EXPUNGE_GMAIL_APP_PASSWORD": g.Password, "EXPUNGE_AUTH_SERVER_ID": "mx.google.com",
		"EXPUNGE_SMTP_HOST": g.Host, "EXPUNGE_SMTP_PORT": fmt.Sprint(g.SMTPPort), "EXPUNGE_IMAP_HOST": g.Host, "EXPUNGE_IMAP_PORT": fmt.Sprint(g.IMAPPort),
		"SSL_CERT_FILE": ca, "EXPUNGE_TEST_PROGRAM": "1", "PATH": os.Getenv("PATH"),
	} {
		env[k] = v
	}
	p := &real{T: t, url: "http://" + addr, g: g}
	for k, v := range env {
		p.env = append(p.env, k+"="+v)
	}
	return p, env
}

func (p *real) command(args ...string) *exec.Cmd {
	c := exec.CommandContext(p.Context(), os.Args[0], args...)
	c.Env = p.env
	return c
}

func (p *real) start() {
	p.Helper()
	p.cmd = p.command()
	p.cmd.Stdout, p.cmd.Stderr = p, p
	if err := p.cmd.Start(); err != nil {
		p.Fatal(err)
	}
	p.wait("the website", func() bool { return p.command("healthcheck").Run() == nil })
}

func (p *real) stop() {
	p.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		p.Fatal(err)
	}
	if err := p.cmd.Wait(); err != nil {
		p.Errorf("stopped with %v:\n%s", err, p.logged())
	}
}

func (p *real) wait(what string, done func() bool) {
	p.Helper()
	for end := time.Now().Add(20 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			p.Fatalf("no sign of %s:\n%s", what, p.logged())
		}
	}
}

func TestProgram(t *testing.T) {
	p, env := process(t)
	if p.command("healthcheck").Run() == nil {
		t.Error("the health check is fine before the program runs")
	}
	p.start()
	if out, err := p.command("serve").CombinedOutput(); err == nil || !strings.Contains(string(out), "already running") {
		t.Errorf("a second program on the same data: %v %s", err, out)
	}

	out, err := p.command("check").CombinedOutput()
	if shows(t, string(out), "ok +Settings: real emails", `ok +Companies: 21\d to 2\d\d`, `ok +Delistd: delistd v?\d`, "ok +Sending emails: ", "ok +Reading emails: "); err != nil {
		t.Errorf("check: %v\n%s", err, out)
	}
	if n := len(p.g.Emails()); n != 0 {
		t.Errorf("the check sent %d emails", n)
	}
	p.g.RefuseLogin(true)
	out, err = p.command("check").CombinedOutput()
	if shows(t, string(out), "PROBLEM +Sending emails: ", "PROBLEM +Reading emails: ", "2 of the checks failed"); err == nil || strings.Contains(string(out), p.g.Password) {
		t.Errorf("check with a wrong password: %v\n%s", err, out)
	}
	p.g.RefuseLogin(false)

	// the admin chooses a password in the dashboard, tests the emails and
	// makes a personal link
	send := func(client *http.Client, path string, form url.Values, lands string) string {
		t.Helper()
		ask := func() (*http.Response, error) { return client.PostForm(p.url+path, form) }
		if form == nil {
			ask = func() (*http.Response, error) { return client.Get(p.url + path) }
		}
		res, err := ask()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		page, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if ok, _ := path2.Match(lands, res.Request.URL.Path); !ok || res.StatusCode != http.StatusOK {
			t.Fatalf("%s leads to %s (%s), want %s", path, res.Request.URL.Path, res.Status, lands)
		}
		return string(page)
	}
	browser := func() *http.Client { jar, _ := cookiejar.New(nil); return &http.Client{Jar: jar} }
	shows(t, p.logged(), "there is no admin password yet.*"+regexp.QuoteMeta(p.url)+"/admin")
	boss := browser()
	const password = "a long password"
	send(boss, "/admin/setup", url.Values{"password": {password}, "again": {password}}, "/admin")
	send(boss, "/admin/emails/test", url.Values{}, "/admin/emails")
	p.wait("the test emails", func() bool {
		return strings.Contains(send(boss, "/admin/emails", nil, "/admin/emails"), "Everything works")
	})
	examples := 0
	for _, e := range p.g.To("admin@operator.example") {
		if strings.HasPrefix(e.Subject, "Example ") {
			examples++
		}
	}
	before := len(p.g.Emails())
	if examples != 6 || before != examples+1 { // and one about the new password
		t.Errorf("%d test emails to the admin and %d emails in total", examples, before)
	}
	link := personalLink.FindStringSubmatch(send(boss, "/admin/invite", url.Values{"name": {"Zoë"}}, "/admin/people/*"))
	if link == nil {
		t.Fatal("the dashboard shows no personal link")
	}

	client := browser()
	send(client, "/t/"+link[1], nil, "/details")
	send(client, "/details", url.Values{"first_name": {"Zoë"}, "last_name": {"Test-Surname"}, "country": {"DE"}, "email": {"zoe@private.example"}}, "/sign")
	send(client, "/sign", url.Values{"agree": {"yes"}, "name": {"Zoë Test-Surname"}}, "/email")
	p.wait("the confirmation email", func() bool { return len(p.g.To("zoe@private.example")) == 1 })
	confirm := regexp.MustCompile(regexp.QuoteMeta(p.url) + `(/confirm/[A-Z2-7]+)`).FindStringSubmatch(p.g.To("zoe@private.example")[0].Text)
	if confirm == nil {
		t.Fatal("no link in the email")
	}
	if n := len(p.g.Emails()); n != before+1 {
		t.Errorf("%d emails before the address is confirmed", n)
	}
	send(client, confirm[1], url.Values{}, "/status")

	// The program sends the first request at once and the next one 30 seconds
	// later. In between it is stopped and started again.
	requests := func() (n int) {
		for _, e := range p.g.Emails() {
			if strings.Contains(e.Subject, "[XP-") {
				n++
			}
		}
		return n
	}
	p.wait("the first request", func() bool { return requests() == 1 })
	p.wait("its record", func() bool { return strings.Contains(must(t, env, "status"), "1 of 23") })
	client.CloseIdleConnections() // the program would wait for them for 5 seconds
	p.stop()
	p.start()
	shows(t, must(t, env, "status"), "Mode: +real emails", `Last 24 hours: +1 of 50`, `Zoë +sending +1 of 23\d`)
	time.Sleep(300 * time.Millisecond)
	if n := requests(); n != 1 {
		t.Errorf("%d requests right after a restart", n)
	}

	// somebody forgot the admin password
	shows(t, send(boss, "/admin", nil, "/admin"), "<h1>Dashboard")
	shows(t, must(t, env, "admin", "reset"), "old admin password doesn't work any more", regexp.QuoteMeta(p.url)+"/admin")
	shows(t, send(boss, "/admin", nil, "/admin"), "Choose the password for your dashboard")
	shows(t, send(boss, "/admin/setup", url.Values{"password": {password + "2"}, "again": {password + "2"}}, "/admin"), "<h1>Dashboard")
	boss.CloseIdleConnections()
	p.stop()
	log := p.logged()
	shows(t, log, "Expunge is running", "Expunge has stopped", "run started")
	for _, private := range []string{"Zoë", "Surname", "private.example", link[1], confirm[1][9:], p.g.Password, password, "127.0.0.1:5"} {
		if strings.Contains(log, private) {
			t.Errorf("the log contains %q:\n%s", private, log)
		}
	}
}

func TestStartNeedsDelistd(t *testing.T) {
	env := settings(t)
	refused(t, env, "delistd doesn't run at /nowhere/delistd", "serve")
	out, err := expunge(t, env, "", "check")
	if shows(t, out, "PROBLEM +Delistd: ", "note +Mail account: not tested"); err == nil {
		t.Error("the check is fine without Delistd")
	}
}
