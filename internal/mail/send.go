// Package mail writes and sends Expunge's own emails: to the people who use it
// and to the admin. Requests to brokers go through Delistd instead.
package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/ricolehn/expunge/internal/store"
)

// Errors that waiting a moment doesn't fix.
var (
	// ErrLogin means the mail server refused the address or password.
	ErrLogin = errors.New("the mail server refused the login")
	// ErrRefused means the server will never take this email.
	ErrRefused = errors.New("the mail server refused the email")
)

// Sender sends through the shared account.
type Sender struct {
	Host     string
	Port     int
	Login    string // also the sender address
	Password string
	ReplyTo  string // the admin
	Domain   string // for Message-IDs
	TLS      *tls.Config
}

// Session is a connection that is logged in and can send several emails.
type Session struct {
	s    *Sender
	c    *smtp.Client
	conn net.Conn
}

// patience is how long the mail server may take for the login or an email.
const patience = 2 * time.Minute

// Open connects and logs in.
func (s *Sender) Open(ctx context.Context) (*Session, error) {
	conf := &tls.Config{}
	if s.TLS != nil {
		conf = s.TLS.Clone()
	}
	conf.ServerName = s.Host
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)))
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(patience))
	var c *smtp.Client
	if s.Port == 465 {
		c = smtp.NewClient(tls.Client(conn, conf))
	} else if c, err = smtp.NewClientStartTLS(conn, conf); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := c.Auth(sasl.NewPlainClient("", s.Login, s.Password)); err != nil {
		_ = c.Close()
		var se *smtp.SMTPError
		if errors.As(err, &se) && se.Code >= 500 {
			return nil, fmt.Errorf("%w (%d)", ErrLogin, se.Code)
		}
		return nil, safe(err)
	}
	return &Session{s, c, conn}, nil
}

// Close says goodbye.
func (x *Session) Close() error {
	defer func() { _ = x.c.Close() }()
	return x.c.Quit()
}

// safe keeps the server's own words out of the log, because they can repeat
// addresses.
func safe(err error) error {
	var se *smtp.SMTPError
	if errors.As(err, &se) {
		return fmt.Errorf("the mail server answered %d", se.Code)
	}
	return err
}

// Check connects and logs in without sending anything.
func (s *Sender) Check(ctx context.Context) error {
	x, err := s.Open(ctx)
	if err != nil {
		return err
	}
	return x.Close()
}

// Send sends one email.
func (s *Sender) Send(ctx context.Context, m store.Mail) error {
	x, err := s.Open(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = x.Close() }()
	return x.Send(m)
}

// Send sends one of several emails.
func (x *Session) Send(m store.Mail) error {
	body, err := x.s.build(m)
	if err != nil {
		return err
	}
	_ = x.conn.SetDeadline(time.Now().Add(patience))
	if err := x.c.SendMail(x.s.Login, []string{m.To}, bytes.NewReader(body)); err != nil {
		var se *smtp.SMTPError
		// 5.4.5 is Gmail's daily limit, which passes
		if errors.As(err, &se) && se.Code >= 500 && se.EnhancedCode != (smtp.EnhancedCode{5, 4, 5}) {
			return fmt.Errorf("%w (%d)", ErrRefused, se.Code)
		}
		return safe(err)
	}
	return nil
}

func (s *Sender) build(m store.Mail) ([]byte, error) {
	var h mail.Header
	h.SetDate(m.CreatedAt)
	h.SetAddressList("From", []*mail.Address{{Name: "Expunge", Address: s.Login}})
	h.SetAddressList("To", []*mail.Address{{Address: m.To}})
	h.SetAddressList("Reply-To", []*mail.Address{{Address: s.ReplyTo}})
	h.SetSubject(m.Subject)
	h.SetMessageID(m.Name() + "@" + s.Domain)
	h.Set("Auto-Submitted", "auto-generated")
	if m.Tag != "" {
		h.Set("X-Expunge-Ref", m.Tag) // lets a deletion find the copy in the sent folder
	}
	var buf bytes.Buffer
	w, err := mail.CreateInlineWriter(&buf, h)
	if err != nil {
		return nil, err
	}
	for _, part := range []struct{ kind, content string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
		var ph mail.InlineHeader
		ph.SetContentType(part.kind, map[string]string{"charset": "utf-8"})
		ph.Set("Content-Transfer-Encoding", "quoted-printable")
		pw, err := w.CreatePart(ph)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(pw, part.content); err != nil {
			return nil, err
		}
		if err := pw.Close(); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil { // writes the last boundary
		return nil, err
	}
	return buf.Bytes(), nil
}
