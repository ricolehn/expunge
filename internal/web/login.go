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
	return s.render(w, r, http.StatusOK, "message", "Expunge has forgotten you", run, messageView{Text: []string{"Everything about you " + when + ".", "To do it all again, ask " + s.operator() + " for a new link. Every company then gets a new request."}})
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
// device, but only as a page: as a picture or a frame in another website, it
// could use up the attempts of whoever looks at that.
func (s *Server) enter(w http.ResponseWriter, r *http.Request) error {
	if use := r.Header.Get("Sec-Fetch-Dest"); use != "" && use != "document" {
		return s.message(w, r, http.StatusForbidden, "This link opens a page", "It can't be used inside another website. Please open it by itself.")
	}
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
	if !s.links.take(from, s.now()) {
		return s.start(w, r, http.StatusTooManyRequests, "", tooMany)
	}
	session, err := s.Store.Login(r.Context(), link)
	if errors.Is(err, store.ErrToken) {
		return s.start(w, r, http.StatusUnauthorized, "", "This link doesn't work. Maybe a part of it is missing, or you have got a newer one. If not, ask "+s.operator()+" for a new link.")
	}
	s.links.giveBack(from)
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
	maxPasswords = 10  // wrong ones from one address
	maxTogether  = 100 // wrong ones from all addresses behind one proxy
	maxLinks     = 100 // wrong ones from one address, although nobody can guess a link
	loginWindow  = 15 * time.Minute
)

// limiter counts failed attempts, in memory only.
type limiter struct {
	each     int // for one origin
	together int // for everybody who comes through the same proxy; 0 is no limit

	mu   sync.Mutex
	seen map[origin]*failures
}

// origin is where an attempt comes from: the address, and the machine that
// passed it on. Without a proxy, both are the same.
type origin struct{ via, addr netip.Addr }

type failures struct {
	count  int
	since  time.Time
	forget *time.Timer
}

// take counts an attempt before it is checked, so that many at the same time
// don't get past the limit. If it was a good one, giveBack undoes that.
func (l *limiter) take(from origin, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	everybody := origin{via: from.via}
	if l.count(from, now) >= l.each || l.together > 0 && l.count(everybody, now) >= l.together {
		return false
	}
	l.add(from, now)
	l.add(everybody, now)
	return true
}

func (l *limiter) giveBack(from origin) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range []origin{from, {via: from.via}} {
		if f := l.seen[key]; f != nil {
			if f.count--; f.count <= 0 {
				f.forget.Stop()
				delete(l.seen, key)
			}
		}
	}
}

func (l *limiter) count(key origin, now time.Time) int {
	if f := l.seen[key]; f != nil && now.Sub(f.since) < loginWindow {
		return f.count
	}
	return 0
}

func (l *limiter) add(key origin, now time.Time) {
	f := l.seen[key]
	if f != nil {
		if now.Sub(f.since) < loginWindow {
			f.count++
			return
		}
		f.forget.Stop()
	}
	if l.seen == nil {
		l.seen = map[origin]*failures{}
	}
	f = &failures{count: 1, since: now}
	l.seen[key] = f
	f.forget = time.AfterFunc(loginWindow, func() { // the privacy notice promises to forget the address
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.seen[key] == f {
			delete(l.seen, key)
		}
	})
}

// client is where a request comes from. The header is only believed if the
// connection comes from this machine or its network, which is where the
// reverse proxy is, and only its last entry, which the proxy added itself.
func client(r *http.Request) origin {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	via, _ := netip.ParseAddr(host)
	via = via.Unmap().WithZone("")
	if !via.IsLoopback() && !via.IsPrivate() && !via.IsLinkLocalUnicast() {
		return origin{customer(via), customer(via)}
	}
	all := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	if last, err := netip.ParseAddr(strings.TrimSpace(all[len(all)-1])); err == nil {
		return origin{via, customer(last)}
	}
	return origin{via, via}
}

// customer makes one address of all that belong to one customer. With IPv6,
// that can be a whole /48 network.
func customer(a netip.Addr) netip.Addr {
	a = a.Unmap().WithZone("")
	if a.Is6() {
		if p, err := a.Prefix(48); err == nil {
			return p.Addr()
		}
	}
	return a
}
