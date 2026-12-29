package web

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/store"
)

// notes are the messages other pages can show on the start page.
var notes = map[string]string{
	"again":   "Please open your personal link again.",
	"out":     "You are logged out on this device. Your personal link still works.",
	"deleted": "Everything about you is deleted. The last copies in the mailbox are removed within a few minutes.",
}

type startView struct {
	Note, Error string
	Elsewhere   string
	Reach       reach
}

// home shows what Expunge is, or leads people to where they are in their run.
func (s *Server) home(w http.ResponseWriter, r *http.Request) error {
	run, err := s.run(r)
	if errors.Is(err, store.ErrNotFound) {
		return s.start(w, r, http.StatusOK, notes[r.URL.Query().Get("m")], "")
	}
	if err != nil {
		return err
	}
	if gone(run) {
		return s.forgotten(w, r, run)
	}
	http.Redirect(w, r, s.place(run), http.StatusSeeOther)
	return nil
}

// forgotten is all that is left of somebody: their link, and the day.
func (s *Server) forgotten(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	when := "is being deleted from Expunge at this moment"
	if !run.DeletedAt.IsZero() {
		when = "was deleted from Expunge on " + mail.Date(run.DeletedAt)
	}
	return s.render(w, r, http.StatusOK, "message", "Expunge has forgotten you", run, messageView{Text: []string{"Everything about you " + when + ".", "To do it all again, ask " + s.operator() + " for a new link."}})
}

func (s *Server) start(w http.ResponseWriter, r *http.Request, status int, note, problem string) error {
	write, err := s.writer(r)
	if err != nil {
		return err
	}
	return s.render(w, r, status, "start", "Get your data deleted", nil, startView{Note: note, Error: problem, Elsewhere: s.elsewhere(r), Reach: s.reach(write)})
}

const tooMany = "Too many attempts. Please wait 15 minutes and try again."

// enter is where a personal link leads. It works again and again, on every
// device.
func (s *Server) enter(w http.ResponseWriter, r *http.Request) error {
	return s.open(w, r, r.PathValue("link"))
}

// login takes a link or token that somebody pasted or typed.
func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	return s.open(w, r, r.PostFormValue("link"))
}

func (s *Server) open(w http.ResponseWriter, r *http.Request, link string) error {
	if run, err := s.run(r); err == nil && run.Link != "" && strings.EqualFold(run.Link, link) {
		http.Redirect(w, r, "/", http.StatusSeeOther) // already here
		return nil
	}
	from := client(r)
	if !s.logins.allowed(from, s.now()) {
		return s.start(w, r, http.StatusTooManyRequests, "", tooMany)
	}
	session, err := s.Store.Login(r.Context(), link)
	if errors.Is(err, store.ErrToken) {
		s.logins.failed(from, s.now())
		return s.start(w, r, http.StatusUnauthorized, "", "This link doesn't work. Maybe a part of it is missing, or you have got a newer one. If not, ask "+s.operator()+" for a new link.")
	}
	if err != nil {
		return err
	}
	s.setCookie(w, personCookie, session, store.SessionLife)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if err := s.Store.Logout(r.Context(), s.cookie(r, personCookie)); err != nil {
		return err
	}
	s.setCookie(w, personCookie, "", 0)
	http.Redirect(w, r, "/?m=out", http.StatusSeeOther)
	return nil
}

const (
	maxLogins   = 10
	loginWindow = 15 * time.Minute
)

// limiter counts failed logins by address, in memory only. Guessing a link is
// hopeless anyway; this keeps the attempts from costing anything. For the
// admin's password it matters.
type limiter struct {
	mu   sync.Mutex
	seen map[netip.Addr]*failures
}

type failures struct {
	count int
	since time.Time
}

func (l *limiter) allowed(from netip.Addr, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.seen[from]
	return f == nil || f.count < maxLogins || now.Sub(f.since) >= loginWindow
}

func (l *limiter) failed(from netip.Addr, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[netip.Addr]*failures{}
	}
	if len(l.seen) >= 10_000 {
		for a, f := range l.seen {
			if now.Sub(f.since) >= loginWindow {
				delete(l.seen, a)
			}
		}
	}
	f := l.seen[from]
	if f == nil || now.Sub(f.since) >= loginWindow {
		f = &failures{since: now}
		l.seen[from] = f
	}
	f.count++
}

// client is where a request comes from. The header is only believed if the
// connection comes from this machine or its network, which is where the
// reverse proxy is, and only its last entry, which the proxy added itself.
// One IPv6 customer has a whole /64 network and counts as one address.
func client(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, _ := netip.ParseAddr(host)
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() {
		all := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if last, err := netip.ParseAddr(strings.TrimSpace(all[len(all)-1])); err == nil {
			addr = last.Unmap()
		}
	}
	if addr.Is6() {
		if p, err := addr.WithZone("").Prefix(64); err == nil {
			return p.Addr()
		}
	}
	return addr
}
