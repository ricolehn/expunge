package mailbox

import (
	"bytes"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strings"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"

	"github.com/ricolehn/expunge/internal/store"
)

// Every letter carries the person's tag twice: in the address answers go to
// and in the subject. Either one can get lost on the way.
var (
	plusTag   = regexp.MustCompile(`(?i)\+([a-z0-9]{8})@`)
	reference = regexp.MustCompile(`(?i)\bXP-([a-z0-9]{8})\b`)
	messageID = regexp.MustCompile(`<([^<>\s]+@[^<>\s]+)>`)
	// Expunge's own emails to a person have the tag in the Message-ID, and in
	// a header of their own in case the server replaces the ID. An address
	// that was mistyped first is only found this way.
	ownID     = regexp.MustCompile(`(?i)<([a-z0-9]{8})\.\d+\.\d+@`)
	ownHeader = regexp.MustCompile(`(?im)^X-Expunge-Ref:\s*([a-z0-9]{8})\b`)
)

// mailText is what can be read of a message.
type mailText struct {
	to, thread, subject, from string
	all                       string // headers and decoded parts
	senders                   []string
}

func read(raw []byte) mailText {
	var t mailText
	dec := &mime.WordDecoder{CharsetReader: charset.Reader}
	var all strings.Builder
	all.Write(raw)
	ent, err := message.Read(bytes.NewReader(raw))
	if ent == nil || (err != nil && !message.IsUnknownCharset(err)) {
		t.all = all.String()
		return t
	}
	get := func(keys ...string) string {
		var out []string
		for _, k := range keys {
			for f := ent.Header.FieldsByKey(k); f.Next(); {
				v := f.Value()
				if d, err := dec.DecodeHeader(v); err == nil {
					v = d
				}
				out = append(out, v)
			}
		}
		return strings.Join(out, "\n")
	}
	t.to = get("To", "Cc", "Delivered-To", "X-Original-To")
	t.thread = get("In-Reply-To", "References")
	t.subject = get("Subject")
	t.from = get("From", "Reply-To", "X-Google-Original-From")
	if a, err := mail.ParseAddress(get("From")); err == nil {
		t.senders = senders(a.Address)
	}
	all.WriteString("\n" + t.to + "\n" + t.thread + "\n" + t.subject + "\n" + t.from + "\n")
	_ = ent.Walk(func(_ []int, part *message.Entity, err error) error {
		if err != nil {
			return nil // unreadable part, or cut off at maxSize
		}
		kind, _, _ := part.Header.ContentType()
		if strings.HasPrefix(kind, "text/") || strings.HasPrefix(kind, "message/") || kind == "" {
			_, _ = io.Copy(&all, part.Body)
			all.WriteString("\n")
		}
		return nil
	})
	t.all = all.String()
	return t
}

// senders are the ways a broker's entry could name this address, the most
// exact first.
func senders(addr string) []string {
	addr = strings.ToLower(addr)
	out := []string{addr}
	_, domain, _ := strings.Cut(addr, "@")
	for strings.Contains(domain, ".") {
		out = append(out, domain)
		_, domain, _ = strings.Cut(domain, ".")
	}
	return out
}

type kind int

const (
	other   kind = iota // nothing to do with a request: stays where it is
	mine                // belongs to one run
	gone                // belongs to somebody whose data is deleted
	unclear             // an answer, but nobody can say about whom
)

// owner finds out whose answer a message is. It goes from strong to weak
// evidence and stops at the first kind that says anything. If that points to
// more than one person, the message goes to nobody: telling somebody about
// another person's request is worse than a lost answer.
func owner(t mailText, d *store.Directory) (kind, string) {
	tags := func(in string, re *regexp.Regexp, runs map[string]bool) {
		for _, m := range re.FindAllStringSubmatch(in, -1) {
			if run, ok := d.Tags[strings.ToLower(m[1])]; ok {
				runs[run] = true
			}
		}
	}
	ids := func(in string, runs map[string]bool) {
		for _, m := range messageID.FindAllStringSubmatch(in, -1) {
			if run, ok := d.MessageIDs[strings.ToLower(m[1])]; ok {
				runs[run] = true
			}
		}
	}
	for _, look := range []func(map[string]bool){
		func(r map[string]bool) { tags(t.to, plusTag, r) },
		func(r map[string]bool) { ids(t.thread, r) },
		func(r map[string]bool) { tags(t.subject, reference, r) },
		func(r map[string]bool) { tags(t.all, reference, r); tags(t.all, plusTag, r); ids(t.all, r) },
	} {
		runs := map[string]bool{}
		look(runs)
		switch {
		case len(runs) > 1:
			return unclear, ""
		case len(runs) == 1:
			for run := range runs {
				if run == "" {
					return gone, ""
				}
				return mine, run
			}
		}
	}
	for _, from := range t.senders {
		if run, ok := d.Senders[from]; ok {
			if run == "" {
				return unclear, ""
			}
			return mine, run
		}
	}
	return other, ""
}

// person recognises the messages that have to go when somebody is deleted.
type person struct {
	tag    string
	ids    map[string]bool // Message-IDs, lower case, without brackets
	emails []string
	name   *regexp.Regexp
}

func newPerson(p store.Purge, ids []string) *person {
	w := &person{tag: strings.ToLower(p.Tag), ids: map[string]bool{}}
	for _, id := range ids {
		if id = strings.ToLower(strings.Trim(id, "<> ")); id != "" {
			w.ids[id] = true
		}
	}
	for _, e := range p.Emails {
		if e != "" {
			w.emails = append(w.emails, strings.ToLower(e))
		}
	}
	if len(p.Name) > 4 {
		w.name = regexp.MustCompile(`(?i)(^|[^\pL])` + regexp.QuoteMeta(p.Name) + `($|[^\pL])`)
	}
	return w
}

// marked reports whether text carries the person's tag, one of the message
// IDs or an email address of theirs.
func (w *person) marked(text string) bool {
	for _, re := range []*regexp.Regexp{plusTag, reference, ownID, ownHeader} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if strings.EqualFold(m[1], w.tag) {
				return true
			}
		}
	}
	for _, m := range messageID.FindAllStringSubmatch(text, -1) {
		if w.ids[strings.ToLower(m[1])] {
			return true
		}
	}
	lower := strings.ToLower(text)
	for _, e := range w.emails {
		if i := strings.Index(lower, e); i >= 0 && (i == 0 || !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789._-+", rune(lower[i-1]))) {
			return true
		}
	}
	return false
}

// mentioned also looks for the name, for mail that Expunge couldn't assign.
func (w *person) mentioned(text string) bool {
	return w.marked(text) || (w.name != nil && w.name.MatchString(text))
}

// remember adds the Message-ID of a message that will be deleted, so that it
// is found again in the trash.
func (w *person) remember(header string) {
	for line := range strings.SplitSeq(strings.ReplaceAll(header, "\r\n ", " "), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "Message-ID") {
			if m := messageID.FindStringSubmatch(value); m != nil {
				w.ids[strings.ToLower(m[1])] = true
			}
		}
	}
}
