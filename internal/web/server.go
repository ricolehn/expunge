// Package web serves the pages: one way through for people, and a dashboard
// for the admin. All of them work without JavaScript, which only keeps numbers
// up to date and copies links.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

// Server needs all of its exported fields.
type Server struct {
	Config   *config.Config
	Store    *store.Store
	Brokers  *brokers.List
	Log      *slog.Logger
	Version  string
	Wake     func()                      // tells the worker that there may be something to do
	TestMail func(context.Context) error // begins to send every kind of email to the admin

	pages  map[string]*template.Template
	assets map[string]asset
	counts map[string]count // companies by country; they don't change while it runs
	links  limiter
	admins limiter
}

//go:embed templates static
var files embed.FS

type asset struct {
	content     []byte
	contentType string
	version     string
}

// Handler returns the whole site.
func (s *Server) Handler() (http.Handler, error) {
	if err := s.load(); err != nil {
		return nil, err
	}
	s.links.each, s.admins.each, s.admins.together = maxLinks, maxPasswords, maxTogether
	mux := http.NewServeMux()
	open := func(pattern string, h handler) { mux.HandleFunc(pattern, s.serve(h)) }
	person := func(pattern string, h personHandler) { mux.HandleFunc(pattern, s.serve(s.withRun(h))) }
	admin := func(pattern string, h handler) { mux.HandleFunc(pattern, s.serve(s.withAdmin(h))) }

	open("GET /{$}", s.home)
	open("GET /t/{link}", s.enter)
	open("POST /login", s.login)
	open("POST /logout", s.logout)
	open("GET /confirm/{secret}", s.showConfirm)
	open("POST /confirm/{secret}", s.confirm)
	open("GET /privacy", s.privacy)
	open("GET /example", s.example)
	open("GET /static/{file}", s.static)
	open("GET /healthz", s.health)

	person("GET /details", s.showDetails)
	person("POST /details", s.saveDetails)
	person("GET /us", s.showUS)
	person("POST /us", s.chooseUS)
	person("GET /sign", s.showSign)
	person("POST /sign", s.sign)
	person("GET /email", s.showEmail)
	person("POST /email/resend", s.resendEmail)
	person("POST /email/change", s.changeEmail)
	person("POST /start-over", s.startOver)
	person("GET /status", s.showStatus)
	person("GET /result", func(w http.ResponseWriter, r *http.Request, run *store.Run) error {
		http.Redirect(w, r, s.place(run), http.StatusSeeOther) // where the results were in v0.1.0
		return nil
	})
	person("POST /start-real", s.startReal)
	person("GET /mail/{id}", s.showMail)
	person("GET /data", s.showData)
	person("POST /data/cancel", s.cancel)
	person("POST /data/delete", s.delete)

	open("GET /admin", s.admin)
	open("POST /admin/setup", s.adminSetup)
	open("POST /admin/login", s.adminLogin)
	open("POST /admin/logout", s.adminLogout)
	admin("GET /admin/password", s.showPassword)
	admin("POST /admin/password", s.changePassword)
	admin("POST /admin/invite", s.invite)
	admin("GET /admin/people/{id}", s.showPerson)
	admin("POST /admin/people/{id}/link", s.newLink)
	admin("POST /admin/people/{id}/stop-link", s.stopLink)
	admin("POST /admin/people/{id}/cancel", s.cancelPerson)
	admin("POST /admin/people/{id}/delete", s.deletePerson)
	admin("POST /admin/people/{id}/export", s.exportPerson)
	admin("GET /admin/emails", s.showEmails)
	admin("POST /admin/emails/test", s.testEmails)
	admin("GET /admin/emails/{number}", s.previewEmail)
	admin("POST /admin/resume", s.resume)
	admin("POST /admin/seen", s.seenNewSecret)

	open("/", func(w http.ResponseWriter, r *http.Request) error {
		return s.message(w, r, http.StatusNotFound, "This page doesn't exist", "The address may be incomplete, or the page has moved.")
	})

	// Other websites can't send forms in a person's name.
	origin := http.NewCrossOriginProtection()
	if err := origin.AddTrustedOrigin(s.Config.BaseURL.Scheme + "://" + s.Config.BaseURL.Host); err != nil {
		return nil, err
	}
	origin.SetDenyHandler(s.serve(func(w http.ResponseWriter, r *http.Request) error {
		return s.message(w, r, http.StatusForbidden, "This didn't come from Expunge", "The form was sent from another website, so nothing was changed. Please open Expunge and try again.")
	}))
	return s.headers(origin.Handler(mux)), nil
}

func (s *Server) load() error {
	s.assets, s.pages = map[string]asset{}, map[string]*template.Template{}
	s.countAll()
	types := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png"}
	static, err := fs.ReadDir(files, "static")
	if err != nil {
		return err
	}
	for _, f := range static {
		content, err := files.ReadFile("static/" + f.Name())
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		s.assets[f.Name()] = asset{content, types[path.Ext(f.Name())], hex.EncodeToString(sum[:6])}
	}

	base, err := template.New("").Funcs(template.FuncMap{
		"asset":  func(name string) string { return "/static/" + name + "?v=" + s.assets[name].version },
		"date":   mail.Date,
		"moment": mail.Moment,
		"field":  newField,
		"lines":  func(l []string) string { return strings.Join(l, "\n") },
		"num":    number,
		"text":   sentence,
		"next":   func(i int) int { return i + 1 },
		"gone":   func(s *results.Summary) int { return s.All.Count(results.Gone) },
	}).ParseFS(files, "templates/layout.html", "templates/parts.html")
	if err != nil {
		return err
	}
	list, err := fs.Glob(files, "templates/*.html")
	if err != nil {
		return err
	}
	for _, f := range list {
		t, err := base.Clone()
		if err == nil {
			t, err = t.ParseFS(files, f)
		}
		if err != nil {
			return err
		}
		s.pages[strings.TrimSuffix(path.Base(f), ".html")] = t
	}
	return nil
}

// sentence makes one out of the text of an error.
func sentence(s string) string {
	first, n := utf8.DecodeRuneInString(s)
	if s = strings.ToUpper(string(first)) + s[n:]; !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "!") {
		s += "."
	}
	return s
}

// number writes 1234 as 1,234.
func number(n int) string {
	out := fmt.Sprint(n)
	for i := len(out) - 3; i > 0; i -= 3 {
		out = out[:i] + "," + out[i:]
	}
	return out
}

func (s *Server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		// Other sites never learn an address of this one, some of which hold a
		// secret. "no-referrer" would hide the origin from ourselves too.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if s.Config.Secure() {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next.ServeHTTP(w, r)
	})
}

type handler func(w http.ResponseWriter, r *http.Request) error

type personHandler func(w http.ResponseWriter, r *http.Request, run *store.Run) error

// serve turns a handler's error into a page. The log gets the pattern of the
// address, never the address, because that may hold a secret.
func (s *Server) serve(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := h(w, r)
		if err == nil || r.Context().Err() != nil {
			return
		}
		// Something else happened first, in another tab or in the worker. The
		// start page knows where to go on.
		if errors.Is(err, store.ErrState) || r.Method == http.MethodPost && errors.Is(err, store.ErrNotFound) {
			to := "/"
			if strings.HasPrefix(r.URL.Path, "/admin") {
				to = "/admin"
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		s.Log.Error("a page failed", "page", r.Pattern, "error", err)
		if err := s.message(w, r, http.StatusInternalServerError, "Something went wrong", "It's not your fault. Please try again in a few minutes. If it stays like this, tell the person who runs this site."); err != nil {
			http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		}
	}
}

// The two cookies: one for people, one for the admin.
const (
	personCookie = "expunge"
	adminCookie  = "expunge-admin"
)

func (s *Server) cookieName(name string) string {
	if s.Config.Secure() {
		return "__Host-" + name
	}
	return name
}

// setCookie stores a session in the browser, or removes it if life is 0.
func (s *Server) setCookie(w http.ResponseWriter, name, value string, life time.Duration) {
	age := int(life.Seconds())
	if age == 0 {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(name), Value: value, Path: "/", MaxAge: age, Secure: s.Config.Secure(), HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func (s *Server) cookie(r *http.Request, name string) string {
	c, err := r.Cookie(s.cookieName(name))
	if err != nil {
		return ""
	}
	return c.Value
}

// run returns the run of whoever is logged in, or store.ErrNotFound.
func (s *Server) run(r *http.Request) (*store.Run, error) {
	return s.Store.Session(r.Context(), s.cookie(r, personCookie))
}

func (s *Server) withRun(h personHandler) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		run, err := s.run(r)
		if errors.Is(err, store.ErrNotFound) {
			http.Redirect(w, r, "/?m=again", http.StatusSeeOther)
			return nil
		}
		if err != nil {
			return err
		}
		if gone(run) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return nil
		}
		return h(w, r, run)
	}
}

// writer has the texts that pages and emails share.
func (s *Server) writer(r *http.Request) (mail.Writer, error) {
	return worker.Writer(r.Context(), s.Config, s.Store)
}

// page is what every template gets; the page's own values are in Data.
type page struct {
	Title    string
	Name     string // of the template
	Run      *store.Run
	Admin    bool   // this is the admin's part of the site
	Boss     bool   // the admin is logged in there
	Dry      string // the notice on every page of a test run
	Version  string
	Operator string
	Contact  string // the admin's address
	Steps    []step
	Data     any
}

func (s *Server) render(w http.ResponseWriter, _ *http.Request, status int, name, title string, run *store.Run, data any) error {
	p := page{Title: title, Name: name, Data: data}
	dry := s.Config.DryRun
	if run != nil && !gone(run) {
		p.Run, p.Steps = run, s.steps(run, name)
		if !run.SignedAt.IsZero() { // until then, the settings decide
			dry = run.DryRun
		}
	}
	if v, ok := data.(statusView); ok && dry && v.Verdict != nil {
		p.Dry = mail.TestNote
	} else if dry {
		p.Dry = "This is a test run. No emails are sent, neither to companies nor to you."
	}
	return s.execute(w, status, p)
}

func (s *Server) execute(w http.ResponseWriter, status int, p page) error {
	p.Operator, p.Contact, p.Version = s.operator(), s.Config.AdminEmail, s.Version
	var out bytes.Buffer
	if err := s.pages[p.Name].ExecuteTemplate(&out, "layout", p); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
	return nil
}

func (s *Server) operator() string {
	if s.Config.OperatorName != "" {
		return s.Config.OperatorName
	}
	return "the person who invited you"
}

type messageView struct {
	Text         []string
	Back, Button string
}

// message shows a page with a heading and a few sentences.
func (s *Server) message(w http.ResponseWriter, r *http.Request, status int, title string, text ...string) error {
	v := messageView{Text: text, Back: "/", Button: "Open Expunge"}
	if strings.HasPrefix(r.URL.Path, "/admin") {
		v.Back, v.Button = "/admin", "Open the dashboard"
	}
	run, err := s.run(r)
	if err != nil {
		run = nil
	}
	return s.render(w, r, status, "message", title, run, v)
}

// email shows an email the way a mail program does. It has its own styles, so
// it is the only kind of page that may use them, and nothing else.
func email(w http.ResponseWriter, m store.Message) error {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(m.HTML))
	return nil
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) error {
	a, ok := s.assets[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return nil
	}
	if r.URL.Query().Get("v") == a.version {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	w.Header().Set("Content-Type", a.contentType)
	_, _ = w.Write(a.content)
	return nil
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.Store.Meta(r.Context(), "health"); err != nil {
		return err
	}
	_, _ = w.Write([]byte("ok\n"))
	return nil
}

func (s *Server) now() time.Time { return s.Store.Now() }
