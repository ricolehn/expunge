// Package testmail is a stand-in for the shared Gmail account in tests.
//
// It serves SMTP and IMAP on loopback with STARTTLS and copies the parts of
// Gmail that matter to Expunge: labels are folders, one message can carry
// several labels, everything outside Spam and Trash is in All Mail, removing a
// message from a label only archives it, and only Trash and Spam delete for
// good. The special folders have German names, so code that looks for English
// ones instead of the special-use attributes fails here.
package testmail

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"mime"
	"net"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/backendutil"
	imapserver "github.com/emersion/go-imap/server"
	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decode non-UTF-8 test mail
	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// Folder names of the fake account.
const (
	Inbox   = "INBOX"
	AllMail = "[Gmail]/Alle Nachrichten"
	Sent    = "[Gmail]/Gesendet"
	Spam    = "[Gmail]/Spam"
	Trash   = "[Gmail]/Papierkorb"
)

var specialUse = map[string]string{
	AllMail: imap.AllAttr,
	Sent:    imap.SentAttr,
	Spam:    imap.JunkAttr,
	Trash:   imap.TrashAttr,
}

// Email is one message the SMTP side accepted.
type Email struct {
	EnvelopeFrom string
	To           string // envelope recipient
	From         string // address in the From header, as the recipient sees it
	FromName     string
	ReplyTo      string
	Subject      string // decoded
	MessageID    string // with angle brackets
	Text         string // decoded text/plain body
	HTML         string // decoded text/html body
	Raw          []byte
	At           time.Time
}

type msg struct {
	raw     []byte
	date    time.Time
	labels  map[string]bool
	spam    bool
	trash   bool
	flags   []string
	deleted map[string]bool   // \Deleted, per folder
	uids    map[string]uint32 // per folder, given out when first listed
}

// Gmail is the fake account.
type Gmail struct {
	Address  string
	Password string
	Host     string
	SMTPPort int
	IMAPPort int
	RootCAs  *x509.CertPool
	CAPEM    []byte

	mu      sync.Mutex
	now     func() time.Time
	msgs    []*msg
	folders []string // user labels, in creation order
	nextUID map[string]uint32
	sent    []Email

	rewriteFrom bool
	badLogin    bool
	logins      int
	refuse      func(from, to string) error
	afterData   func(Email) error
	hangUp      func(Email) bool
	onSend      func(Email)
	imapDown    bool

	smtpSrv *smtp.Server
	imapSrv *imapserver.Server
	stopped sync.Once
}

// Start runs the account until Stop.
func Start(address, password string) (*Gmail, error) {
	g := &Gmail{Address: address, Password: password, Host: "127.0.0.1", now: time.Now, nextUID: map[string]uint32{}}
	cert, pool, caPEM, err := selfSigned()
	if err != nil {
		return nil, err
	}
	g.RootCAs, g.CAPEM = pool, caPEM
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}}

	smtpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g.SMTPPort = smtpLn.Addr().(*net.TCPAddr).Port
	s := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) { return &smtpSession{g: g, conn: c}, nil }))
	s.Domain, s.TLSConfig = "smtp.test", tlsCfg
	s.ErrorLog = log.New(io.Discard, "", 0)
	g.smtpSrv = s
	go func() { _ = s.Serve(smtpLn) }()

	imapLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g.IMAPPort = imapLn.Addr().(*net.TCPAddr).Port
	i := imapserver.New(imapBackend{g})
	i.TLSConfig = tlsCfg.Clone()
	i.ErrorLog = log.New(io.Discard, "", 0)
	g.imapSrv = i
	go func() { _ = i.Serve(imapLn) }()
	return g, nil
}

// Stop closes both servers.
func (g *Gmail) Stop() {
	g.stopped.Do(func() {
		_ = g.smtpSrv.Close()
		_ = g.imapSrv.Close()
	})
}

func selfSigned() (tls.Certificate, *x509.CertPool, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Expunge test CA"},
		NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// ---- switches ----

func (g *Gmail) set(f func()) { g.mu.Lock(); defer g.mu.Unlock(); f() }

// SetClock replaces the clock used for received dates. It is called from other
// goroutines.
func (g *Gmail) SetClock(now func() time.Time) { g.set(func() { g.now = now }) }

// SetTime stops that clock at t.
func (g *Gmail) SetTime(t time.Time) { g.SetClock(func() time.Time { return t }) }

// RewriteFrom makes the account replace a From address it doesn't know, plus
// addresses included, by its own, as Gmail does for addresses that are not
// under "Send mail as".
func (g *Gmail) RewriteFrom(on bool) { g.set(func() { g.rewriteFrom = on }) }

// RefuseLogin makes SMTP and IMAP logins fail.
func (g *Gmail) RefuseLogin(on bool) { g.set(func() { g.badLogin = on }) }

// IMAPDown makes only IMAP logins fail.
func (g *Gmail) IMAPDown(on bool) { g.set(func() { g.imapDown = on }) }

// Refuse sets the answer to RCPT TO; a nil result accepts.
func (g *Gmail) Refuse(f func(from, to string) error) { g.set(func() { g.refuse = f }) }

// AfterData sets the answer to a complete message; an error means the message
// was not accepted.
func (g *Gmail) AfterData(f func(Email) error) { g.set(func() { g.afterData = f }) }

// HangUp decides which messages are accepted without telling the client: the
// connection just closes, so the client can't know.
func (g *Gmail) HangUp(f func(Email) bool) { g.set(func() { g.hangUp = f }) }

// OnSend is called for every accepted message.
func (g *Gmail) OnSend(f func(Email)) { g.set(func() { g.onSend = f }) }

// ErrLimit is what Gmail answers when the daily limit is used up.
var ErrLimit = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 4, 5},
	Message: "Daily user sending limit exceeded. For more information on Gmail sending limits go to https://support.google.com/a/answer/166852"}

// ErrNoUser is a permanent refusal of one recipient.
var ErrNoUser = &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "No such user"}

// ---- what happened ----

// Emails lists the accepted messages, oldest first.
func (g *Gmail) Emails() []Email {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.sent)
}

// Logins counts the attempts to log in, over SMTP and IMAP.
func (g *Gmail) Logins() int { g.mu.Lock(); defer g.mu.Unlock(); return g.logins }

// To lists the accepted messages to one address.
func (g *Gmail) To(addr string) []Email {
	var out []Email
	for _, e := range g.Emails() {
		if strings.EqualFold(e.To, addr) {
			out = append(out, e)
		}
	}
	return out
}

// Count is how many messages a folder holds.
func (g *Gmail) Count(folder string) int { return len(g.Raw(folder)) }

// Raw returns the messages in a folder, oldest first.
func (g *Gmail) Raw(folder string) [][]byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out [][]byte
	for _, m := range g.msgs {
		if m.in(folder) {
			out = append(out, m.raw)
		}
	}
	return out
}

// Everything returns every message the account still stores anywhere.
func (g *Gmail) Everything() [][]byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out [][]byte
	for _, m := range g.msgs {
		out = append(out, m.raw)
	}
	return out
}

// Folders lists the labels clients created.
func (g *Gmail) Folders() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.folders)
}

// ---- delivery ----

// Deliver puts a raw message into a folder (INBOX, Spam or a label).
func (g *Gmail) Deliver(folder string, raw []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deliver(folder, raw)
}

func (g *Gmail) deliver(folder string, raw []byte) {
	m := &msg{raw: raw, date: g.now(), labels: map[string]bool{}, deleted: map[string]bool{}, uids: map[string]uint32{}}
	switch folder {
	case Spam:
		m.spam = true
	case Trash:
		m.trash = true
	default:
		if !g.has(folder) {
			g.folders = append(g.folders, folder)
		}
		m.labels[folder] = true
	}
	g.msgs = append(g.msgs, m)
}

// Reply describes an answer to a sent message.
type Reply struct {
	From      string // "Name <address>" or an address
	To        string // default: the From address of the original
	Subject   string // default: Re: + original subject
	Body      string
	NoThread  bool // leave out In-Reply-To and References
	Quote     bool // append the original letter, quoted
	Unsigned  bool // no passing Authentication-Results
	Folder    string
	ExtraHead []string
}

// Reply delivers an answer to orig.
func (g *Gmail) Reply(orig Email, r Reply) {
	if r.To == "" {
		r.To = orig.From
	}
	if r.Subject == "" {
		r.Subject = "Re: " + orig.Subject
	}
	if r.Folder == "" {
		r.Folder = Inbox
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	addr := r.From
	if a, err := mail.ParseAddress(r.From); err == nil {
		addr = a.Address
	}
	domain := addr[strings.LastIndex(addr, "@")+1:]
	var b strings.Builder
	h := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, v) }
	h("Delivered-To", g.Address)
	if !r.Unsigned {
		h("Authentication-Results", fmt.Sprintf("mx.google.com; dkim=pass header.i=@%s header.s=s1; spf=pass smtp.mailfrom=%s; dmarc=pass (p=NONE sp=NONE dis=NONE) header.from=%s", domain, addr, domain))
	}
	h("From", r.From)
	h("To", r.To)
	h("Subject", mime.QEncoding.Encode("utf-8", r.Subject))
	h("Date", g.now().Format(time.RFC1123Z))
	h("Message-ID", fmt.Sprintf("<%s@%s>", strings.ToLower(rand.Text()), domain))
	if !r.NoThread {
		h("In-Reply-To", orig.MessageID)
		h("References", orig.MessageID)
	}
	for _, e := range r.ExtraHead {
		b.WriteString(e + "\r\n")
	}
	h("MIME-Version", "1.0")
	h("Content-Type", "text/plain; charset=utf-8")
	h("Content-Transfer-Encoding", "8bit")
	b.WriteString("\r\n")
	b.WriteString(crlf(r.Body) + "\r\n")
	if r.Quote {
		fmt.Fprintf(&b, "\r\nOn %s, %s wrote:\r\n", orig.At.Format("Mon, 2 Jan 2006 at 15:04"), orig.From)
		for l := range strings.Lines(orig.Text) {
			b.WriteString("> " + strings.TrimRight(l, "\r\n") + "\r\n")
		}
	}
	g.deliver(r.Folder, []byte(b.String()))
}

// Bounce delivers the kind of report Gmail writes when a recipient's server
// refuses a message.
func (g *Gmail) Bounce(orig Email) {
	head, _, _ := bytes.Cut(orig.Raw, []byte("\r\n\r\n"))
	b := "=_bounce"
	raw := strings.Join([]string{
		"Delivered-To: " + g.Address,
		"Return-Path: <>",
		"Authentication-Results: mx.google.com; dkim=pass header.i=@googlemail.com header.s=s1; spf=none; dmarc=pass (p=QUARANTINE) header.from=googlemail.com",
		"From: Mail Delivery Subsystem <mailer-daemon@googlemail.com>",
		"To: " + g.Address,
		"Auto-Submitted: auto-replied",
		"Subject: Delivery Status Notification (Failure)",
		"References: " + orig.MessageID,
		"In-Reply-To: " + orig.MessageID,
		"X-Failed-Recipients: " + orig.To,
		"Message-ID: <" + strings.ToLower(rand.Text()) + "@mx.google.com>",
		"Date: " + g.now().Format(time.RFC1123Z),
		"MIME-Version: 1.0",
		`Content-Type: multipart/report; boundary="` + b + `"; report-type=delivery-status`,
		"",
		"--" + b,
		"Content-Type: text/plain; charset=UTF-8",
		"",
		"** Address not found **",
		"",
		"Your message wasn't delivered to " + orig.To + " because the address couldn't be found, or is unable to receive mail.",
		"",
		"The response from the remote server was:",
		"550 5.1.1 The email account that you tried to reach does not exist.",
		"--" + b,
		"Content-Type: message/delivery-status",
		"",
		"Reporting-MTA: dns; googlemail.com",
		"",
		"Final-Recipient: rfc822; " + orig.To,
		"Action: failed",
		"Status: 5.1.1",
		"--" + b,
		"Content-Type: message/rfc822",
		"",
		string(head),
		"",
		"--" + b + "--",
		"",
	}, "\r\n")
	g.Deliver(Inbox, []byte(raw))
}

func crlf(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
}

// ---- SMTP ----

type smtpSession struct {
	g      *Gmail
	conn   *smtp.Conn
	authed bool
	from   string
	to     []string
}

func (s *smtpSession) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *smtpSession) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, user, pass string) error {
		s.g.mu.Lock()
		defer s.g.mu.Unlock()
		s.g.logins++
		if s.g.badLogin || !strings.EqualFold(user, s.g.Address) || pass != s.g.Password {
			return &smtp.SMTPError{Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "Username and Password not accepted."}
		}
		s.authed = true
		return nil
	}), nil
}

func (s *smtpSession) Reset()        { s.from, s.to = "", nil }
func (s *smtpSession) Logout() error { return nil }

func (s *smtpSession) Mail(from string, _ *smtp.MailOptions) error {
	if !s.authed {
		return smtp.ErrAuthRequired
	}
	s.from = from
	return nil
}

func (s *smtpSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	s.g.mu.Lock()
	refuse := s.g.refuse
	s.g.mu.Unlock()
	if refuse != nil {
		if err := refuse(s.from, to); err != nil {
			return err
		}
	}
	s.to = append(s.to, to)
	return nil
}

func (s *smtpSession) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	g := s.g
	g.mu.Lock()
	rewrite, afterData, hangUp, onSend := g.rewriteFrom, g.afterData, g.hangUp, g.onSend
	g.mu.Unlock()
	if rewrite {
		raw = rewriteFromHeader(raw, g.Address)
	}
	for _, to := range s.to {
		e, err := parse(raw)
		if err != nil {
			return err
		}
		e.EnvelopeFrom, e.To = s.from, to
		if afterData != nil {
			if err := afterData(e); err != nil {
				return err
			}
		}
		g.mu.Lock()
		e.At = g.now()
		g.sent = append(g.sent, e)
		g.deliver(Sent, raw)
		g.mu.Unlock()
		if onSend != nil {
			onSend(e)
		}
		if hangUp != nil && hangUp(e) {
			_ = s.conn.Conn().Close() // no answer to the end of DATA
			return errors.New("closed")
		}
	}
	return nil
}

func rewriteFromHeader(raw []byte, own string) []byte {
	br := bufio.NewReader(bytes.NewReader(raw))
	h, err := textproto.ReadHeader(br)
	if err != nil {
		return raw
	}
	from, err := mail.ParseAddress(h.Get("From"))
	if err != nil || strings.EqualFold(from.Address, own) {
		return raw
	}
	h.Set("X-Google-Original-From", h.Get("From"))
	h.Set("From", (&mail.Address{Name: from.Name, Address: own}).String())
	var out bytes.Buffer
	_ = textproto.WriteHeader(&out, h)
	_, _ = io.Copy(&out, br)
	return out.Bytes()
}

func parse(raw []byte) (Email, error) {
	ent, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return Email{}, err
	}
	e := Email{Raw: raw, MessageID: ent.Header.Get("Message-Id")}
	dec := new(mime.WordDecoder)
	e.Subject, _ = dec.DecodeHeader(ent.Header.Get("Subject"))
	if a, err := mail.ParseAddress(ent.Header.Get("From")); err == nil {
		e.From, e.FromName = a.Address, a.Name
	}
	if a, err := mail.ParseAddress(ent.Header.Get("Reply-To")); err == nil {
		e.ReplyTo = a.Address
	}
	err = ent.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil {
			return err
		}
		ct, _, _ := part.Header.ContentType()
		if ct != "text/plain" && ct != "text/html" && ct != "" {
			return nil
		}
		b, err := io.ReadAll(part.Body)
		if err != nil {
			return err
		}
		if ct == "text/html" {
			e.HTML = string(b)
		} else {
			e.Text = strings.ReplaceAll(string(b), "\r\n", "\n")
		}
		return nil
	})
	return e, err
}

// ---- IMAP ----

func (m *msg) in(folder string) bool {
	switch folder {
	case Trash:
		return m.trash
	case Spam:
		return m.spam && !m.trash
	case AllMail:
		return !m.trash && !m.spam
	default:
		return m.labels[folder] && !m.trash && !m.spam
	}
}

type imapBackend struct{ g *Gmail }

func (b imapBackend) Login(_ *imap.ConnInfo, user, pass string) (backend.User, error) {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	b.g.logins++
	if b.g.badLogin || b.g.imapDown || !strings.EqualFold(user, b.g.Address) || pass != b.g.Password {
		return nil, backend.ErrInvalidCredentials
	}
	return imapUser(b), nil
}

type imapUser struct{ g *Gmail }

func (u imapUser) Username() string { return u.g.Address }
func (u imapUser) Logout() error    { return nil }

func (u imapUser) ListMailboxes(bool) ([]backend.Mailbox, error) {
	u.g.mu.Lock()
	defer u.g.mu.Unlock()
	var out []backend.Mailbox
	for _, n := range append([]string{Inbox, AllMail, Sent, Spam, Trash}, u.g.folders...) {
		out = append(out, &imapBox{u.g, n})
	}
	return out, nil
}

func (g *Gmail) has(name string) bool {
	return name == Inbox || specialUse[name] != "" || slices.Contains(g.folders, name)
}

func (u imapUser) GetMailbox(name string) (backend.Mailbox, error) {
	u.g.mu.Lock()
	defer u.g.mu.Unlock()
	if strings.EqualFold(name, Inbox) {
		name = Inbox
	}
	if !u.g.has(name) {
		return nil, backend.ErrNoSuchMailbox
	}
	return &imapBox{u.g, name}, nil
}

func (u imapUser) CreateMailbox(name string) error {
	u.g.mu.Lock()
	defer u.g.mu.Unlock()
	if u.g.has(name) {
		return backend.ErrMailboxAlreadyExists
	}
	u.g.folders = append(u.g.folders, name)
	return nil
}

// DeleteMailbox removes the label, not the messages, like Gmail.
func (u imapUser) DeleteMailbox(name string) error {
	u.g.mu.Lock()
	defer u.g.mu.Unlock()
	i := slices.Index(u.g.folders, name)
	if i < 0 {
		return backend.ErrNoSuchMailbox
	}
	u.g.folders = slices.Delete(u.g.folders, i, i+1)
	for _, m := range u.g.msgs {
		delete(m.labels, name)
	}
	return nil
}

func (u imapUser) RenameMailbox(string, string) error { return errors.New("not supported") }

type imapBox struct {
	g    *Gmail
	name string
}

func (b *imapBox) Name() string { return b.name }

func (b *imapBox) Info() (*imap.MailboxInfo, error) {
	info := &imap.MailboxInfo{Delimiter: "/", Name: b.name}
	if a := specialUse[b.name]; a != "" {
		info.Attributes = []string{"\\HasNoChildren", a}
	}
	return info, nil
}

// view lists this folder's messages with their UIDs. Callers hold the lock.
func (b *imapBox) view() []*msg {
	var out []*msg
	for _, m := range b.g.msgs {
		if !m.in(b.name) {
			continue
		}
		if m.uids[b.name] == 0 {
			b.g.nextUID[b.name]++
			m.uids[b.name] = b.g.nextUID[b.name]
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(x, y *msg) int { return int(x.uids[b.name]) - int(y.uids[b.name]) })
	return out
}

func (b *imapBox) each(uid bool, set *imap.SeqSet, f func(seq uint32, m *msg)) {
	for i, m := range b.view() {
		id := uint32(i + 1)
		if uid {
			id = m.uids[b.name]
		}
		if set.Contains(id) {
			f(uint32(i+1), m)
		}
	}
}

func (b *imapBox) flags(m *msg) []string {
	f := slices.Clone(m.flags)
	if m.deleted[b.name] {
		f = append(f, imap.DeletedFlag)
	}
	return f
}

func (b *imapBox) Status(items []imap.StatusItem) (*imap.MailboxStatus, error) {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	v := b.view()
	st := imap.NewMailboxStatus(b.name, items)
	st.Flags = []string{imap.SeenFlag, imap.DeletedFlag, imap.AnsweredFlag, imap.FlaggedFlag}
	st.PermanentFlags = []string{"\\*"}
	st.Messages, st.UidNext, st.UidValidity = uint32(len(v)), b.g.nextUID[b.name]+1, 1
	return st, nil
}

func (b *imapBox) SetSubscribed(bool) error { return nil }
func (b *imapBox) Check() error             { return nil }

func (b *imapBox) ListMessages(uid bool, set *imap.SeqSet, items []imap.FetchItem, ch chan<- *imap.Message) error {
	defer close(ch)
	b.g.mu.Lock()
	var out []*imap.Message
	b.each(uid, set, func(seq uint32, m *msg) {
		if f, err := b.fetch(seq, m, items); err == nil {
			out = append(out, f)
		}
	})
	b.g.mu.Unlock()
	for _, m := range out {
		ch <- m
	}
	return nil
}

func (b *imapBox) fetch(seq uint32, m *msg, items []imap.FetchItem) (*imap.Message, error) {
	f := imap.NewMessage(seq, items)
	headerBody := func() (textproto.Header, io.Reader) {
		br := bufio.NewReader(bytes.NewReader(m.raw))
		h, _ := textproto.ReadHeader(br)
		return h, br
	}
	for _, item := range items {
		switch item {
		case imap.FetchEnvelope:
			h, _ := headerBody()
			f.Envelope, _ = backendutil.FetchEnvelope(h)
		case imap.FetchBody, imap.FetchBodyStructure:
			h, r := headerBody()
			f.BodyStructure, _ = backendutil.FetchBodyStructure(h, r, item == imap.FetchBodyStructure)
		case imap.FetchFlags:
			f.Flags = b.flags(m)
		case imap.FetchInternalDate:
			f.InternalDate = m.date
		case imap.FetchRFC822Size:
			f.Size = uint32(len(m.raw))
		case imap.FetchUid:
			f.Uid = m.uids[b.name]
		default:
			sec, err := imap.ParseBodySectionName(item)
			if err != nil {
				return nil, err
			}
			h, r := headerBody()
			l, _ := backendutil.FetchBodySection(h, r, sec)
			f.Body[sec] = l
		}
	}
	return f, nil
}

func (b *imapBox) SearchMessages(uid bool, c *imap.SearchCriteria) ([]uint32, error) {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	var ids []uint32
	view := b.view()
	// "*" is the highest number there is, so "9:*" means "5:9" if the last
	// message is number 5.
	if c.Uid != nil && len(view) > 0 {
		last := view[len(view)-1].uids[b.name]
		for i, r := range c.Uid.Set {
			if r.Stop == 0 {
				c.Uid.Set[i] = imap.Seq{Start: min(r.Start, last), Stop: max(r.Start, last)}
			}
		}
	}
	for i, m := range view {
		ent, _ := message.Read(bytes.NewReader(m.raw))
		if ent == nil {
			continue
		}
		ok, err := backendutil.Match(ent, uint32(i+1), m.uids[b.name], m.date, b.flags(m), c)
		if err != nil || !ok {
			continue
		}
		if uid {
			ids = append(ids, m.uids[b.name])
		} else {
			ids = append(ids, uint32(i+1))
		}
	}
	return ids, nil
}

func (b *imapBox) CreateMessage(_ []string, _ time.Time, body imap.Literal) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	b.g.Deliver(b.name, raw)
	return nil
}

func (b *imapBox) UpdateMessagesFlags(uid bool, set *imap.SeqSet, op imap.FlagsOp, flags []string) error {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	b.each(uid, set, func(_ uint32, m *msg) {
		all := backendutil.UpdateFlags(b.flags(m), op, flags)
		m.deleted[b.name] = slices.Contains(all, imap.DeletedFlag)
		m.flags = slices.DeleteFunc(all, func(f string) bool { return f == imap.DeletedFlag })
	})
	return nil
}

func (b *imapBox) CopyMessages(uid bool, set *imap.SeqSet, dest string) error {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	return b.copyTo(uid, set, dest, false)
}

// MoveMessages is Gmail's MOVE: add the new label, drop the old one.
func (b *imapBox) MoveMessages(uid bool, set *imap.SeqSet, dest string) error {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	return b.copyTo(uid, set, dest, true)
}

func (b *imapBox) copyTo(uid bool, set *imap.SeqSet, dest string, move bool) error {
	if !b.g.has(dest) {
		return backend.ErrNoSuchMailbox
	}
	b.each(uid, set, func(_ uint32, m *msg) {
		if move {
			delete(m.labels, b.name)
			delete(m.deleted, b.name)
		}
		switch dest {
		case Trash:
			m.trash, m.spam, m.labels = true, false, map[string]bool{}
		case Spam:
			m.spam, m.trash = true, false
		case AllMail:
			m.spam, m.trash = false, false
		default:
			if move || b.name == Spam || b.name == Trash {
				m.spam, m.trash = false, false
			}
			m.labels[dest] = true
		}
		delete(m.uids, dest)
		delete(m.deleted, dest)
	})
	return nil
}

// Expunge deletes for good only in Trash and Spam. Elsewhere it takes the
// label off and leaves the message in All Mail.
func (b *imapBox) Expunge() error {
	b.g.mu.Lock()
	defer b.g.mu.Unlock()
	b.g.msgs = slices.DeleteFunc(b.g.msgs, func(m *msg) bool {
		if !m.in(b.name) || !m.deleted[b.name] {
			return false
		}
		if b.name == Trash || b.name == Spam {
			return true
		}
		delete(m.labels, b.name)
		delete(m.deleted, b.name)
		return false
	})
	return nil
}
