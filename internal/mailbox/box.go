// Package mailbox files the answers in the shared account by person, and
// deletes what belongs to somebody.
//
// Every person's answers go into a folder of their own, and that person's
// Delistd only reads that folder. Delistd can't do this itself: it would
// credit an answer without a thread reference to whoever wrote to that broker
// last.
package mailbox

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// ErrLogin means the server refused the address or password.
var ErrLogin = errors.New("the mailbox refused the login")

// Account is the shared mailbox.
type Account struct {
	Host     string
	Port     int
	Login    string
	Password string
	TLS      *tls.Config
}

const (
	parent     = "Expunge"
	unassigned = "Unassigned" // broker mail that could be about several people
)

// box is an open connection.
type box struct {
	c     *client.Client
	sep   string
	root  string            // what every folder name has to start with, such as "INBOX."
	names []string          // folders that can be opened
	use   map[string]string // special use to folder; Gmail's names depend on its language
}

// with opens the mailbox for the time f runs.
func (a *Account) with(ctx context.Context, f func(*box) error) error {
	conf := &tls.Config{}
	if a.TLS != nil {
		conf = a.TLS.Clone()
	}
	conf.ServerName = a.Host
	addr, dialer := net.JoinHostPort(a.Host, strconv.Itoa(a.Port)), &net.Dialer{Timeout: 30 * time.Second}
	var c *client.Client
	var err error
	// The same rule as Delistd's, which gets the same settings: port 993 is
	// encrypted from the start, all others have to switch to it.
	if a.Port == 993 {
		c, err = client.DialWithDialerTLS(dialer, addr, conf)
	} else if c, err = client.DialWithDialer(dialer, addr); err == nil {
		if err = c.StartTLS(conf); err != nil {
			_ = c.Terminate()
		}
	}
	if err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	c.Timeout = 2 * time.Minute
	defer context.AfterFunc(ctx, func() { _ = c.Terminate() })()
	defer func() { _ = c.Logout() }()

	if err := c.Login(a.Login, a.Password); err != nil {
		if c.State() == imap.NotAuthenticatedState {
			return ErrLogin
		}
		return fmt.Errorf("mailbox: %w", err)
	}
	b := &box{c: c, sep: "/", use: map[string]string{}}
	if err := b.list(); err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	if err := f(b); err != nil {
		return fmt.Errorf("mailbox: %w", err)
	}
	return ctx.Err()
}

func (b *box) list() error {
	ch, done := make(chan *imap.MailboxInfo, 32), make(chan error, 1)
	go func() { done <- b.c.List("", "*", ch) }()
	b.names = nil
	inside := 0
	for m := range ch {
		if m.Delimiter != "" {
			b.sep = m.Delimiter
		}
		if slices.Contains(m.Attributes, imap.NoSelectAttr) {
			continue
		}
		b.names = append(b.names, m.Name)
		if len(m.Name) > 6 && strings.EqualFold(m.Name[:5], "INBOX") && m.Name[5:6] == m.Delimiter {
			inside++
		}
		for _, use := range []string{imap.AllAttr, imap.JunkAttr, imap.TrashAttr} {
			if slices.ContainsFunc(m.Attributes, func(a string) bool { return strings.EqualFold(a, use) }) {
				b.use[use] = m.Name
			}
		}
	}
	if err := <-done; err != nil {
		return err
	}
	// Some servers only allow folders below the inbox.
	if inside > 0 && inside == len(b.names)-1 {
		b.root = "INBOX" + b.sep
	}
	// Servers that don't name the special folders usually call them this.
	for use, names := range map[string][]string{imap.JunkAttr: {"Spam", "Junk"}, imap.TrashAttr: {"Trash"}} {
		for _, n := range names {
			if b.use[use] == "" && slices.Contains(b.names, b.root+n) {
				b.use[use] = b.root + n
			}
		}
	}
	return nil
}

func (b *box) folder(leaf string) string { return b.root + parent + b.sep + leaf }

func (b *box) ensure(name string) error {
	if slices.Contains(b.names, name) {
		return nil
	}
	if up := b.root + parent; !slices.Contains(b.names, up) {
		_ = b.c.Create(up) // not every server needs or wants this
	}
	if err := b.c.Create(name); err != nil {
		return err
	}
	b.names = append(b.names, name)
	return nil
}

// Info says what kind of mailbox this is.
type Info struct{ Trash, Spam, All string }

// Check opens the mailbox without changing anything.
func (a *Account) Check(ctx context.Context) (Info, error) {
	var i Info
	err := a.with(ctx, func(b *box) error {
		i = Info{Trash: b.use[imap.TrashAttr], Spam: b.use[imap.JunkAttr], All: b.use[imap.AllAttr]}
		return nil
	})
	return i, err
}

// Folder makes sure the folder for a tag exists and returns its name.
func (a *Account) Folder(ctx context.Context, tag string) (string, error) {
	var name string
	err := a.with(ctx, func(b *box) error {
		name = b.folder(tag)
		return b.ensure(name)
	})
	return name, err
}

// uids lists the messages of the open folder that match.
func (b *box) uids(c *imap.SearchCriteria) ([]uint32, error) {
	ids, err := b.c.UidSearch(c)
	slices.Sort(ids)
	return ids, err
}

const (
	chunk   = 50
	maxSize = 256 << 10 // how much of a message is looked at
)

// each fetches a part of every given message and calls f.
func (b *box) each(ids []uint32, what *imap.BodySectionName, f func(uid uint32, content []byte)) error {
	for part := range slices.Chunk(ids, chunk) {
		set := new(imap.SeqSet)
		set.AddNum(part...)
		ch, done := make(chan *imap.Message, chunk), make(chan error, 1)
		go func() { done <- b.c.UidFetch(set, []imap.FetchItem{imap.FetchUid, what.FetchItem()}, ch) }()
		for m := range ch {
			if l := m.GetBody(what); l != nil {
				content := make([]byte, l.Len())
				n, _ := l.Read(content)
				for n < len(content) {
					k, err := l.Read(content[n:])
					if n += k; err != nil {
						break
					}
				}
				f(m.Uid, content[:n])
			}
		}
		if err := <-done; err != nil {
			return err
		}
	}
	return nil
}

// headers are the fields that show whose message it is.
var headers = &imap.BodySectionName{Peek: true, BodyPartName: imap.BodyPartName{Specifier: imap.HeaderSpecifier, Fields: []string{
	"From", "To", "Cc", "Reply-To", "Delivered-To", "X-Original-To", "X-Google-Original-From", "Subject", "Message-ID", "In-Reply-To", "References", "X-Expunge-Ref",
}}}

// whole is the message, cut off if it is very long.
var whole = &imap.BodySectionName{Peek: true, Partial: []int{0, maxSize}}

func (b *box) move(ids []uint32, to string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := b.ensure(to); err != nil {
		return err
	}
	set := new(imap.SeqSet)
	set.AddNum(ids...)
	return b.c.UidMove(set, to)
}

// erase deletes messages of the open folder. In Gmail this is only for good in
// the trash; elsewhere it just takes the label off.
func (b *box) erase(ids []uint32) error {
	if len(ids) == 0 {
		return nil
	}
	set := new(imap.SeqSet)
	set.AddNum(ids...)
	if err := b.c.UidStore(set, imap.FormatFlagsOp(imap.AddFlags, true), []any{imap.DeletedFlag}, nil); err != nil {
		return err
	}
	return b.c.Expunge(nil)
}
