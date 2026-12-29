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
	shows(t, must(t, env, "help"), `token create --label "Alice"`, "run delete <run id>")
	shows(t, must(t, env, "version"), "^expunge dev, with the companies of Delistd v")
	refused(t, env, `there is no command "nonsense"`, "nonsense")
	refused(t, env, `there is no command "token nonsense"`, "token", "nonsense")
	refused(t, env, `there is no command "token"`, "token")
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
func fill(t *testing.T, s *store.Store, token string) *store.Run {
	t.Helper()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	session, err := s.Login(ctx, token, true)
	ok(err)
	r, err := s.Session(ctx, session)
	ok(err)
	ok(s.SaveDetails(ctx, r.ID, person.Details{FirstName: "Zoë", LastName: "Test-Surname", Country: "DE", Email: "zoe@private.example", Phone: "+49 30 1234567"}))
	var secret string
	ok(s.Submit(ctx, r.ID, func(_ *store.Run, x string) store.Message {
		secret = x
		return store.Message{Subject: "x", Text: "x", HTML: "x"}
	}))
	_, err = s.ConfirmEmail(ctx, secret)
	ok(err)
	ok(s.Sign(ctx, r.ID, "Zoë Test-Surname", "I authorize.", false))
	r, err = s.Run(ctx, r.ID)
	ok(err)
	return r
}

func TestCommands(t *testing.T) {
	env := settings(t)
	shows(t, must(t, env, "status"), "dry run, nothing is sent", "Sending: +not paused", "0 of 50", "There are no runs")

	out := must(t, env, "token", "create", "--label", "Zoë")
	shows(t, out, `Token for Zoë: ([A-Z2-7]{5}-){4}[A-Z2-7]{6}`, "https://expunge.example.com/", "only time the token is shown", "It works until")
	secret := regexp.MustCompile(`([A-Z2-7]{5}-){4}[A-Z2-7]{6}`).FindString(out)
	id := regexp.MustCompile(`ID for other commands is (\w+)\.`).FindStringSubmatch(out)[1]
	other := regexp.MustCompile(`commands is (\w+)\.`).FindStringSubmatch(must(t, env, "token", "create", "-label=Yan"))[1]
	list := must(t, env, "token", "list")
	if shows(t, list, id+` +Zoë +new`, other+` +Yan +new`); strings.Contains(list, secret) || strings.Contains(list, secret[:5]) {
		t.Error("the list shows the token")
	}

	s, err := store.Open(filepath.Join(env["EXPUNGE_DATA_DIR"], "expunge.db"), []byte(env["EXPUNGE_SECRET"]))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	r := fill(t, s, secret)
	if _, err := s.Promote(t.Context(), 2, true, func(*store.Run) []brokers.Broker {
		return []brokers.Broker{{ID: "one", Name: "One & Sons", Email: "a@one.example", Website: "https://one.example", Region: "eu"}, {ID: "two", Name: "Two", Email: "a@two.example", Region: "eu"}}
	}, func(*store.Run, string) store.Message { return store.Message{Subject: "x", Text: "x", HTML: "x"} }); err != nil {
		t.Fatal(err)
	}
	if err := s.SimulateSending(t.Context(), r.ID, []string{"one"}); err != nil {
		t.Fatal(err)
	}
	shows(t, must(t, env, "status"), r.ID+` +Zoë +sending \(dry run\) +1 of 2 +\d{4}-\d\d-\d\d +-`)
	shows(t, must(t, env, "token", "list"), id+` +Zoë +used +\S+ +- +`+r.ID+` +sending`)

	// a copy of the data for the person
	var copied struct {
		Token         string         `json:"token_label"`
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
	if copied.Token != "Zoë" || copied.Details.LastName != "Test-Surname" || copied.Details.Phone != "+49 30 1234567" || copied.Authorization.Name != "Zoë Test-Surname" || copied.Authorization.Text != "I authorize." ||
		len(copied.Requests) != 2 || copied.Requests[0].Company != "One & Sons" || copied.Requests[0].Result != "No response" || copied.Requests[1].Result != "Not contacted yet" || !strings.Contains(copied.Emails, "Expunge/"+r.Tag) {
		t.Errorf("copy: %s", doc)
	}

	// somebody lost their token
	out = must(t, env, "token", "replace", id)
	fresh := regexp.MustCompile(`([A-Z2-7]{5}-){4}[A-Z2-7]{6}`).FindString(out)
	if shows(t, out, "The old token has stopped working", "Token for Zoë"); fresh == secret || strings.Contains(out, "It works until") {
		t.Errorf("replaced with:\n%s", out)
	}
	if _, err := s.Login(t.Context(), secret, true); err == nil {
		t.Error("the old token still works")
	}
	session, err := s.Login(t.Context(), fresh, true)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.Session(t.Context(), session); err != nil || again.ID != r.ID {
		t.Errorf("the new token leads to %v, %v", again, err)
	}

	shows(t, must(t, env, "token", "revoke", id), "Nobody can log in", "The run goes on. To stop it: expunge run cancel "+r.ID)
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

	token := regexp.MustCompile(`([A-Z2-7]{5}-){4}[A-Z2-7]{6}`).FindString(must(t, env, "token", "create", "--label", "Zoë"))
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	post := func(path string, form url.Values, lands string) {
		t.Helper()
		res, err := client.PostForm(p.url+path, form)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.Request.URL.Path != lands || res.StatusCode != http.StatusOK {
			t.Fatalf("%s leads to %s (%s), want %s", path, res.Request.URL.Path, res.Status, lands)
		}
	}
	post("/login", url.Values{"token": {token}}, "/details/name")
	post("/details/name", url.Values{"first_name": {"Zoë"}, "last_name": {"Test-Surname"}, "country": {"DE"}}, "/details/contact")
	post("/details/contact", url.Values{"email": {"zoe@private.example"}}, "/details/address")
	post("/details/address", nil, "/details/check")
	post("/submit", nil, "/email")
	p.wait("the confirmation email", func() bool { return len(p.g.To("zoe@private.example")) == 1 })
	link := regexp.MustCompile(regexp.QuoteMeta(p.url) + `(/confirm/[A-Z2-7]+)`).FindStringSubmatch(p.g.To("zoe@private.example")[0].Text)
	if link == nil {
		t.Fatal("no link in the email")
	}
	post(link[1], nil, "/sign")
	if n := len(p.g.Emails()); n != 1 {
		t.Errorf("%d emails before the signature", n)
	}
	post("/sign", url.Values{"agree": {"yes"}, "name": {"Zoë Test-Surname"}, "us": {"no"}}, "/status")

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
	p.stop()
	log := p.logged()
	shows(t, log, "Expunge is running", "Expunge has stopped", "run started")
	for _, private := range []string{"Zoë", "Surname", "private.example", token, link[1][9:], p.g.Password, "127.0.0.1:5"} {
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
