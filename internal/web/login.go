package web

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/ricolehn/expunge/internal/store"
)

// notes are the messages other pages can show on the start page.
var notes = map[string]string{
	"again":   "Please log in again.",
	"out":     "You are logged out.",
	"deleted": "Everything about you is deleted. The last copies in the mailbox are removed within a few minutes. Your token doesn't work any more.",
}

type loginView struct{ Note, Error string }

// home shows the login, or leads people to where they are in their run.
func (s *Server) home(w http.ResponseWriter, r *http.Request) error {
	run, err := s.run(r)
	if errors.Is(err, store.ErrNotFound) {
		return s.render(w, r, http.StatusOK, "login", "Log in", nil, loginView{Note: notes[r.URL.Query().Get("m")]})
	}
	if err != nil {
		return err
	}
	http.Redirect(w, r, s.place(run), http.StatusSeeOther)
	return nil
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	refuse := func(status int, text string) error {
		return s.render(w, r, status, "login", "Log in", nil, loginView{Error: text})
	}
	from := client(r)
	if !s.logins.allowed(from, s.now()) {
		return refuse(http.StatusTooManyRequests, "Too many attempts. Please wait 15 minutes and try again.")
	}
	session, err := s.Store.Login(r.Context(), r.PostFormValue("token"), s.Config.DryRun)
	if errors.Is(err, store.ErrToken) {
		s.logins.failed(from, s.now())
		return refuse(http.StatusUnauthorized, "This token doesn't work. Please check it for typing mistakes. A token also stops working if nobody uses it for 14 days, or after everything is deleted.")
	}
	if err != nil {
		return err
	}
	s.setCookie(w, session, 24*60*60)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(s.cookieName()); err == nil {
		if err := s.Store.Logout(r.Context(), c.Value); err != nil {
			return err
		}
	}
	s.setCookie(w, "", -1)
	http.Redirect(w, r, "/?m=out", http.StatusSeeOther)
	return nil
}

const (
	maxLogins   = 10
	loginWindow = 15 * time.Minute
)

// limiter counts failed logins by address, in memory only. Guessing a token
// is hopeless anyway; this keeps the attempts from costing anything.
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
