// Package web serves the pages. All of them work without JavaScript, which
// only keeps the numbers on the status page up to date.
package web

import (
	"bytes"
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

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/store"
)

// Server needs all of its exported fields.
type Server struct {
	Config  *config.Config
	Store   *store.Store
	Brokers *brokers.List
	Log     *slog.Logger
	Wake    func() // tells the worker that there may be something to do

	pages   map[string]*template.Template
	assets  map[string]asset
	overall reach // the settings and the list don't change while it runs
	logins  limiter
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
	mux := http.NewServeMux()
	open := func(pattern string, h handler) { mux.HandleFunc(pattern, s.serve(h)) }
	person := func(pattern string, h personHandler) { mux.HandleFunc(pattern, s.serve(s.withRun(h))) }

	open("GET /{$}", s.home)
	open("POST /login", s.login)
	open("POST /logout", s.logout)
	open("GET /confirm/{secret}", s.showConfirm)
	open("POST /confirm/{secret}", s.confirm)
	open("GET /privacy", s.privacy)
	open("GET /static/{file}", s.static)
	open("GET /healthz", s.health)

	person("GET /details/{step}", s.showDetails)
	person("POST /details/{step}", s.saveDetails)
	person("POST /submit", s.submit)
	person("GET /email", s.showEmail)
	person("POST /email/resend", s.resendEmail)
	person("POST /email/change", s.changeEmail)
	person("POST /start-over", s.startOver)
	person("GET /us", s.showUS)
	person("POST /us", s.chooseUS)
	person("GET /sign", s.showSign)
	person("POST /sign", s.sign)
	person("GET /status", s.showStatus)
	person("GET /result", s.showResult)
	person("GET /data", s.showData)
	person("POST /data/cancel", s.cancel)
	person("POST /data/delete", s.delete)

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
	s.overall = s.reach()
	types := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml"}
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
		"field":  newField,
		"lines":  func(l []string) string { return strings.Join(l, "\n") },
		"linked": s.linked,
		"num":    number,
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

// number writes 1234 as 1,234.
func number(n int) string {
	out := fmt.Sprint(n)
	for i := len(out) - 3; i > 0; i -= 3 {
		out = out[:i] + "," + out[i:]
	}
	return out
}

// linked shows the text of an email with working links to this site. All
// other addresses stay plain text.
func (s *Server) linked(text string) template.HTML {
	var out strings.Builder
	own := strings.TrimSuffix(s.Config.URL(""), "/") + "/"
	for i, part := range strings.Split(text, own) {
		if i > 0 {
			n := strings.IndexFunc(part, func(r rune) bool {
				return !strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567/abcdefghijklmnopqrstuvwxyz", r)
			})
			if n < 0 {
				n = len(part)
			}
			url := template.HTMLEscapeString(own + part[:n])
			out.WriteString(`<a href="` + url + `">` + url + `</a>`)
			part = part[n:]
		}
		out.WriteString(template.HTMLEscapeString(part))
	}
	return template.HTML(out.String()) //nolint:gosec // escaped piece by piece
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
		if errors.Is(err, store.ErrState) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		s.Log.Error("a page failed", "page", r.Pattern, "error", err)
		if err := s.message(w, r, http.StatusInternalServerError, "Something went wrong", "It's not your fault. Please try again in a few minutes. If it stays like this, tell the person who runs this site."); err != nil {
			http.Error(w, "Something went wrong.", http.StatusInternalServerError)
		}
	}
}

func (s *Server) cookieName() string {
	if s.Config.Secure() {
		return "__Host-expunge"
	}
	return "expunge"
}

func (s *Server) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(), Value: value, Path: "/", MaxAge: maxAge, Secure: s.Config.Secure(), HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

// run returns the run of whoever is logged in, or store.ErrNotFound.
func (s *Server) run(r *http.Request) (*store.Run, error) {
	c, err := r.Cookie(s.cookieName())
	if err != nil {
		return nil, store.ErrNotFound
	}
	return s.Store.Session(r.Context(), c.Value)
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
		return h(w, r, run)
	}
}

// page is what every template gets; the page's own values are in Data.
type page struct {
	Title    string
	Run      *store.Run
	Dry      bool
	Operator string
	Admin    string
	Steps    []step
	Data     any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name, title string, run *store.Run, data any) error {
	p := page{Title: title, Run: run, Dry: s.Config.DryRun, Operator: s.operator(), Admin: s.Config.AdminEmail, Data: data}
	if run != nil {
		p.Dry = run.DryRun
		p.Steps = s.steps(run, name)
	}
	var out bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&out, "layout", p); err != nil {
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

// message shows a page with a heading and a few sentences.
func (s *Server) message(w http.ResponseWriter, r *http.Request, status int, title string, text ...string) error {
	run, err := s.run(r)
	if err != nil {
		run = nil
	}
	return s.render(w, r, status, "message", title, run, text)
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
