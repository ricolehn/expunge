package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/record"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

// boss reports whether the admin is logged in.
func (s *Server) boss(r *http.Request) (bool, error) {
	c := s.cookie(r, adminCookie)
	if c == "" {
		return false, nil
	}
	return s.Store.AdminSession(r.Context(), c)
}

func (s *Server) withAdmin(h handler) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		ok, err := s.boss(r)
		if err != nil {
			return err
		}
		if !ok {
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return nil
		}
		return h(w, r)
	}
}

func (s *Server) renderAdmin(w http.ResponseWriter, status int, name, title string, in bool, data any) error {
	return s.execute(w, status, page{Title: title, Name: name, Admin: true, Boss: in, Data: data})
}

// elsewhere returns the right address if somebody has opened another one, for
// example the one in the home network. Logging in only works at the right one.
func (s *Server) elsewhere(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// A reverse proxy may pass on its own name for this server.
	proxied := r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("Forwarded") != ""
	if proxied || strings.EqualFold(strings.Trim(host, "[]"), s.Config.BaseURL.Hostname()) {
		return ""
	}
	return s.Config.URL(strings.TrimPrefix(r.URL.Path, "/"))
}

// ---- the password ----

const shortestPassword = 10

type adminView struct {
	Note, Error string
	Until       time.Time // the first password can be chosen
	Elsewhere   string
	Shortest    int
}

var adminNotes = map[string]string{
	"out":     "You are logged out.",
	"changed": "Your password is changed. You are logged out everywhere else.",
	"deleted": "Everything about this person is deleted. The last copies in the mailbox are removed within a few minutes.",
	"removed": "The invitation is removed, and its link doesn't work any more.",
	"new":     "The link is ready.",
	"link":    "This is the new link. The old one doesn't work any more.",
	"stopped": "The link doesn't work any more. A run that has started goes on.",
	"cancel":  "The run is cancelled. Nothing more is sent.",
	"resumed": "Expunge goes on sending.",
}

// admin is the dashboard, or the way to it.
func (s *Server) admin(w http.ResponseWriter, r *http.Request) error {
	in, err := s.boss(r)
	if err != nil {
		return err
	}
	if in {
		return s.dashboard(w, r)
	}
	return s.gate(w, r, http.StatusOK, "")
}

func (s *Server) gate(w http.ResponseWriter, r *http.Request, status int, problem string) error {
	exists, until, err := s.Store.Admin(r.Context())
	if err != nil {
		return err
	}
	v := adminView{Note: adminNotes[r.URL.Query().Get("m")], Error: problem, Until: until, Elsewhere: s.elsewhere(r), Shortest: shortestPassword}
	switch {
	case exists:
		return s.renderAdmin(w, status, "admin-login", "Log in as admin", false, v)
	case until.IsZero():
		return s.renderAdmin(w, status, "admin-closed", "The time to choose a password is over", false, v)
	}
	return s.renderAdmin(w, status, "admin-setup", "Choose your admin password", false, v)
}

func (s *Server) enterAdmin(w http.ResponseWriter, r *http.Request, session, note string) {
	s.setCookie(w, adminCookie, session, store.AdminLife)
	to := "/admin"
	if note != "" {
		to += "?m=" + note
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func badPassword(password, again string) string {
	switch {
	case utf8.RuneCountInString(password) < shortestPassword:
		return fmt.Sprintf("Please use at least %d characters. Three or four random words are good and easy to remember.", shortestPassword)
	case password != again:
		return "The two passwords are different. Please type the same one twice."
	}
	return ""
}

// adminSetup stores the password somebody chooses on the first visit.
func (s *Server) adminSetup(w http.ResponseWriter, r *http.Request) error {
	password := r.PostFormValue("password")
	if bad := badPassword(password, r.PostFormValue("again")); bad != "" {
		return s.gate(w, r, http.StatusUnprocessableEntity, bad)
	}
	session, err := s.Store.CreateAdmin(r.Context(), password)
	if errors.Is(err, store.ErrState) { // too late, or somebody was faster
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return nil
	}
	if err != nil {
		return err
	}
	s.Log.Info("the admin password is set")
	if err := s.notify(r.Context(), "the admin password is set", "Somebody has just chosen the admin password on the dashboard. If that was you, everything is fine."); err != nil {
		return err
	}
	s.enterAdmin(w, r, session, "")
	return nil
}

var errTooMany = errors.New("too many wrong passwords")

// withPassword does something that checks the admin's password, unless there
// were too many wrong ones.
func (s *Server) withPassword(r *http.Request, check func(context.Context) error) error {
	from := client(r)
	if !s.admins.take(from, s.now()) {
		return errTooMany
	}
	err := check(r.Context())
	if !errors.Is(err, store.ErrPassword) {
		s.admins.giveBack(from)
	}
	return err
}

func (s *Server) adminLogin(w http.ResponseWriter, r *http.Request) error {
	var session string
	err := s.withPassword(r, func(ctx context.Context) (err error) {
		session, err = s.Store.LoginAdmin(ctx, r.PostFormValue("password"))
		return err
	})
	switch {
	case errors.Is(err, errTooMany):
		return s.gate(w, r, http.StatusTooManyRequests, tooMany)
	case errors.Is(err, store.ErrPassword):
		s.Log.Warn("somebody tried to log in as admin with a wrong password")
		return s.gate(w, r, http.StatusUnauthorized, "This password is wrong.")
	case err != nil:
		return err
	}
	s.enterAdmin(w, r, session, "")
	return nil
}

func (s *Server) adminLogout(w http.ResponseWriter, r *http.Request) error {
	if err := s.Store.LogoutAdmin(r.Context(), s.cookie(r, adminCookie)); err != nil {
		return err
	}
	s.setCookie(w, adminCookie, "", 0)
	http.Redirect(w, r, "/admin?m=out", http.StatusSeeOther)
	return nil
}

func (s *Server) showPassword(w http.ResponseWriter, _ *http.Request) error {
	return s.renderAdmin(w, http.StatusOK, "admin-password", "Change your password", true, adminView{Shortest: shortestPassword})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) error {
	refuse := func(status int, text string) error {
		return s.renderAdmin(w, status, "admin-password", "Change your password", true, adminView{Error: text, Shortest: shortestPassword})
	}
	password := r.PostFormValue("password")
	if bad := badPassword(password, r.PostFormValue("again")); bad != "" {
		return refuse(http.StatusUnprocessableEntity, bad)
	}
	var session string
	err := s.withPassword(r, func(ctx context.Context) (err error) {
		session, err = s.Store.ChangeAdmin(ctx, r.PostFormValue("old"), password)
		return err
	})
	switch {
	case errors.Is(err, errTooMany):
		return refuse(http.StatusTooManyRequests, tooMany)
	case errors.Is(err, store.ErrPassword):
		return refuse(http.StatusUnauthorized, "Your old password is wrong.")
	case err != nil:
		return err
	}
	s.Log.Info("the admin password is changed")
	if err := s.notify(r.Context(), "the admin password is changed", "Somebody has just changed the admin password on the dashboard. If that was you, everything is fine."); err != nil {
		return err
	}
	s.enterAdmin(w, r, session, "changed")
	return nil
}

// notify writes to the admin about something somebody else could have done.
// A test run doesn't send any emails.
func (s *Server) notify(ctx context.Context, subject, text string) error {
	if s.Config.DryRun {
		return nil
	}
	write, err := worker.Writer(ctx, s.Config, s.Store)
	if err != nil {
		return err
	}
	if err := s.Store.NotifyAdmin(ctx, s.Config.AdminEmail, "", write.Admin(subject, text, "If it wasn't you, somebody else can use your dashboard. Run “expunge admin reset” on your server and choose a new password right away.")); err != nil {
		return err
	}
	s.Wake()
	return nil
}

// ---- the dashboard ----

// check is one thing that has to be done before real emails.
type check struct {
	Title, Text  string
	Setting      string
	Done         bool
	Link, Button string
}

// guest is one person as the admin sees them: how far they are, but nothing
// they entered.
type guest struct {
	Token store.Token
	Run   *store.Run // nil until they have entered something
	State string     // in a few words
	Meter *meter
	Test  bool
	Sum   *results.Summary // once somebody was contacted
}

// Name is what the admin called the person.
func (g guest) Name() string {
	if g.Token.Label == "" {
		return "Without a name"
	}
	return g.Token.Label
}

type dashboardView struct {
	Note      string
	Live      bool
	Checks    []check
	Ready     bool // everything but the switch is done
	Tested    bool
	Trouble   []string
	Paused    time.Time
	Why       string
	NewSecret bool
	People    []guest
	Standing  int // real runs that wait for the end of the test
	Sent      int
	PerDay    int
	Limit     *meter
	Rise      time.Time
	RiseTo    int
	Fixed     bool
	Totals    store.Totals
	Read      time.Time
	Per       string
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	write, err := s.writer(r)
	if err != nil {
		return err
	}
	v := dashboardView{Note: adminNotes[r.URL.Query().Get("m")], Live: !s.Config.DryRun, Fixed: s.Config.DailyTotal > 0, PerDay: write.Quota.Total(s.now()), Per: mail.People(s.Config.MaxActive)}
	v.Rise, v.RiseTo = write.Quota.Next(s.now())

	test, err := worker.LastMailTest(ctx, s.Store)
	if err != nil {
		return err
	}
	v.Tested = test.Passed()
	if !v.Live {
		v.Checks, v.Ready = s.checks(test)
	}
	secret, err := s.Store.Meta(ctx, store.MetaNewSecret)
	if err != nil {
		return err
	}
	v.NewSecret = secret != ""
	if v.Trouble, err = worker.Trouble(ctx, s.Store); err != nil {
		return err
	}
	if v.Live {
		if v.Paused, v.Why, err = worker.Paused(ctx, s.Store); err != nil {
			return err
		}
		if v.Read, err = worker.LastRead(ctx, s.Store); err != nil {
			return err
		}
	}
	if v.Sent, err = s.Store.Recent(ctx); err != nil {
		return err
	}
	v.Limit = newMeter("Requests in the last 24 hours", number(v.Sent)+" of "+number(v.PerDay), v.Sent, v.PerDay)
	if v.Totals, err = s.Store.AllTotals(ctx); err != nil {
		return err
	}
	if v.People, err = s.guests(ctx); err != nil {
		return err
	}
	for _, g := range v.People {
		if g.Run == nil {
			continue
		}
		if !v.Live && !g.Run.DryRun && g.Run.State.Running() {
			v.Standing++
		}
		for i, line := range v.Trouble { // the log only has the number of a run
			if g.Token.Label != "" {
				v.Trouble[i] = strings.ReplaceAll(line, "run "+g.Run.ID, "the run of "+g.Token.Label)
			}
		}
	}
	return s.renderAdmin(w, http.StatusOK, "admin", "Dashboard", true, v)
}

// checks is the way from the test to real emails.
func (s *Server) checks(test *worker.MailTest) (list []check, ready bool) {
	list = []check{
		{Title: "Your name", Done: s.Config.OperatorName != "", Text: "People should know who runs this. Enter your name in this setting:", Setting: "EXPUNGE_OPERATOR_NAME"},
		{Title: "The app password of the email account", Done: s.Config.Mail.Password != "", Text: "Expunge needs it to send and read emails. Enter the 16 letters from Google in this setting:", Setting: "EXPUNGE_GMAIL_APP_PASSWORD"},
		{Title: "The email test", Done: test.Passed(), Text: "Sends every kind of email to you once and checks both logins.", Link: "/admin/emails", Button: "Test the emails"},
	}
	ready = true
	for _, c := range list {
		ready = ready && c.Done
	}
	return list, ready
}

func (s *Server) guests(ctx context.Context) ([]guest, error) {
	tokens, err := s.Store.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	runs, err := s.Store.Runs(ctx)
	if err != nil {
		return nil, err
	}
	of := map[string]*store.Run{}
	for _, run := range runs {
		of[run.ID] = run
	}
	out := make([]guest, 0, len(tokens))
	for i := len(tokens) - 1; i >= 0; i-- { // newest first
		g, err := s.guest(ctx, tokens[i], of[tokens[i].RunID])
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}

func (s *Server) guest(ctx context.Context, t store.Token, run *store.Run) (guest, error) {
	g := guest{Token: t, Run: run}
	if run == nil {
		if g.State = "Hasn't entered anything yet"; !t.RevokedAt.IsZero() {
			g.State = "The link is stopped"
		}
		return g, nil
	}
	g.Test = run.DryRun
	if run.State != store.StateDraft && run.State != store.StateQueued {
		sum, err := s.summary(ctx, run)
		if err != nil {
			return g, err
		}
		if sum.All.Total+sum.Planned > 0 {
			g.Sum = sum
		}
	}
	switch run.State {
	case store.StateDraft:
		switch {
		case run.Unconfirmed():
			g.State = "Has to confirm the email address"
		case run.Details.Complete():
			g.State = "Has to sign"
		default:
			g.State = "Is filling in the form"
		}
	case store.StateQueued:
		pos, err := s.Store.QueuePosition(ctx, run.ID)
		if err != nil {
			return g, err
		}
		g.State = "Number " + number(pos) + " in the queue"
	case store.StateSending:
		g.State = "Sending"
		if g.Sum != nil {
			total := g.Sum.All.Total + g.Sum.Planned
			g.Meter = newMeter("Requests sent", number(g.Sum.All.Total)+" of "+number(total), g.Sum.All.Total, total)
		}
	case store.StateWaiting:
		days := int(s.Config.ReplyWait / day)
		today := min(days, int(s.now().Sub(run.SentAt)/day)+1)
		g.State = "Waiting for answers"
		g.Meter = newMeter("Waiting time", "Day "+number(today)+" of "+number(days), today, days)
	case store.StateComplete:
		g.State = "Finished on " + mail.Date(run.FinishedAt)
	case store.StateCancelled:
		g.State = "Cancelled on " + mail.Date(run.FinishedAt)
	}
	return g, nil
}

func (s *Server) resume(w http.ResponseWriter, r *http.Request) error {
	if err := worker.Resume(r.Context(), s.Store); err != nil {
		return err
	}
	s.Wake()
	http.Redirect(w, r, "/admin?m=resumed", http.StatusSeeOther)
	return nil
}

func (s *Server) seenNewSecret(w http.ResponseWriter, r *http.Request) error {
	if err := s.Store.SetMeta(r.Context(), store.MetaNewSecret, ""); err != nil {
		return err
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
	return nil
}

// ---- people ----

const longestLabel = 80

func (s *Server) invite(w http.ResponseWriter, r *http.Request) error {
	label := []rune(strings.Join(strings.Fields(r.PostFormValue("name")), " "))
	t, err := s.Store.CreateToken(r.Context(), string(label[:min(len(label), longestLabel)]))
	if err != nil {
		return err
	}
	http.Redirect(w, r, "/admin/people/"+t.ID+"?m=new", http.StatusSeeOther)
	return nil
}

type personView struct {
	guest
	Note    string
	Error   string
	Link    string // empty if it is stopped
	Invite  string // a text to go with the link
	Mailto  template.URL
	Dates   []fact
	Verdict *verdict
}

func (s *Server) person(r *http.Request) (guest, error) {
	t, err := s.Store.Token(r.Context(), r.PathValue("id"))
	if err != nil {
		return guest{}, err
	}
	var run *store.Run
	if t.RunID != "" {
		if run, err = s.Store.Run(r.Context(), t.RunID); err != nil {
			return guest{}, err
		}
	}
	return s.guest(r.Context(), t, run)
}

// noPerson leads back to the dashboard if somebody is gone in the meantime.
func (s *Server) noPerson(w http.ResponseWriter, r *http.Request, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return nil
	}
	return err
}

func (s *Server) showPerson(w http.ResponseWriter, r *http.Request) error {
	return s.renderPerson(w, r, http.StatusOK, "")
}

func (s *Server) renderPerson(w http.ResponseWriter, r *http.Request, status int, problem string) error {
	g, err := s.person(r)
	if err != nil {
		return s.noPerson(w, r, err)
	}
	v := personView{guest: g, Note: adminNotes[r.URL.Query().Get("m")], Error: problem}
	if g.Token.RevokedAt.IsZero() {
		v.Link = s.Config.URL("t/" + g.Token.Link)
		v.Invite = "With this link you can have your data deleted by data brokers. It takes about two minutes, and everything else happens by itself:\n" + v.Link + "\n\nIt's your personal link and always works, so keep it and don't pass it on."
		v.Mailto = template.URL("mailto:?subject=" + url.PathEscape("Get your data deleted") + "&body=" + url.PathEscape(v.Invite)) //nolint:gosec // both parts are escaped
	}
	add := func(name string, t time.Time) {
		if !t.IsZero() {
			v.Dates = append(v.Dates, fact{name, mail.Date(t)})
		}
	}
	add("Invited", g.Token.CreatedAt)
	if run := g.Run; run != nil {
		add("Signed", run.SignedAt)
		add("Email address confirmed", run.ConfirmedAt)
		add("Started", run.StartedAt)
		add("Last request sent", run.SentAt)
		if run.Over() {
			add("Finished", run.FinishedAt)
			add("Everything is deleted", run.FinishedAt.Add(s.Config.DeleteAfter))
		}
		if g.Sum != nil && g.Sum.All.Total > 0 {
			v.Verdict = judge(g.Sum.All, run.Over()).forAdmin()
		}
	}
	return s.renderAdmin(w, status, "admin-person", g.Name(), true, v)
}

func (s *Server) backToPerson(w http.ResponseWriter, r *http.Request, note string) error {
	http.Redirect(w, r, "/admin/people/"+url.PathEscape(r.PathValue("id"))+"?m="+note, http.StatusSeeOther)
	return nil
}

func (s *Server) newLink(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.Store.ReplaceToken(r.Context(), r.PathValue("id")); err != nil {
		return s.noPerson(w, r, err)
	}
	return s.backToPerson(w, r, "link")
}

func (s *Server) stopLink(w http.ResponseWriter, r *http.Request) error {
	if err := s.Store.RevokeToken(r.Context(), r.PathValue("id")); err != nil {
		return s.noPerson(w, r, err)
	}
	return s.backToPerson(w, r, "stopped")
}

func (s *Server) cancelPerson(w http.ResponseWriter, r *http.Request) error {
	g, err := s.person(r)
	if err != nil {
		return s.noPerson(w, r, err)
	}
	if g.Run == nil {
		return store.ErrState
	}
	if err := s.Store.Cancel(r.Context(), g.Run.ID); err != nil {
		return err
	}
	s.Wake()
	return s.backToPerson(w, r, "cancel")
}

func (s *Server) deletePerson(w http.ResponseWriter, r *http.Request) error {
	g, err := s.person(r)
	if err != nil {
		return s.noPerson(w, r, err)
	}
	if g.Run == nil {
		if err := s.Store.RemoveToken(r.Context(), g.Token.ID); err != nil {
			return err
		}
		http.Redirect(w, r, "/admin?m=removed", http.StatusSeeOther)
		return nil
	}
	if r.PostFormValue("sure") != "yes" {
		return s.renderPerson(w, r, http.StatusUnprocessableEntity, "Please tick the box first. This can't be undone.")
	}
	if err := s.Store.Delete(r.Context(), g.Run.ID); err != nil {
		return err
	}
	s.Wake()
	http.Redirect(w, r, "/admin?m=deleted", http.StatusSeeOther)
	return nil
}

// exportPerson hands out everything about somebody who asks for a copy. It is
// the only place where the dashboard shows what a person entered, so it asks
// for the password again.
func (s *Server) exportPerson(w http.ResponseWriter, r *http.Request) error {
	err := s.withPassword(r, func(ctx context.Context) error { return s.Store.CheckAdmin(ctx, r.PostFormValue("password")) })
	switch {
	case errors.Is(err, errTooMany):
		return s.renderPerson(w, r, http.StatusTooManyRequests, tooMany)
	case errors.Is(err, store.ErrPassword):
		return s.renderPerson(w, r, http.StatusUnauthorized, "This password is wrong, so nothing was exported.")
	case err != nil:
		return err
	}
	g, err := s.person(r)
	if err != nil {
		return s.noPerson(w, r, err)
	}
	if g.Run == nil {
		return store.ErrState
	}
	rec, err := record.Of(r.Context(), s.Store, g.Run.ID)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="expunge-`+g.Token.ID+`.json"`)
	return rec.Write(w)
}

// ---- emails ----

type emailsView struct {
	To       string
	Examples []mail.Example
	Test     *worker.MailTest
	Running  bool
	Password bool // there is one, so the test can work
	Sender   string
}

func (s *Server) showEmails(w http.ResponseWriter, r *http.Request) error {
	test, err := worker.LastMailTest(r.Context(), s.Store)
	if err != nil {
		return err
	}
	write, err := s.writer(r)
	if err != nil {
		return err
	}
	return s.renderAdmin(w, http.StatusOK, "admin-emails", "Emails", true, emailsView{To: s.Config.AdminEmail, Sender: s.Config.Mail.Address, Examples: write.Examples(),
		Test: test, Running: test.Running(s.now()), Password: s.Config.Mail.Password != ""})
}

func (s *Server) testEmails(w http.ResponseWriter, r *http.Request) error {
	if err := s.TestMail(r.Context()); err != nil {
		return err
	}
	http.Redirect(w, r, "/admin/emails", http.StatusSeeOther)
	return nil
}

func (s *Server) previewEmail(w http.ResponseWriter, r *http.Request) error {
	write, err := s.writer(r)
	if err != nil {
		return err
	}
	all := write.Examples()
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || n < 1 || n > len(all) {
		http.Redirect(w, r, "/admin/emails", http.StatusSeeOther)
		return nil
	}
	return email(w, all[n-1].Message)
}
