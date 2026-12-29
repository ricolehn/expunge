package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/person"
)

type fixture struct {
	*Store
	t   *testing.T
	ctx context.Context
	dir string
	now time.Time
}

func open(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dir: t.TempDir(), now: time.Date(2027, 1, 11, 9, 0, 0, 0, time.UTC)}
	s, err := Open(filepath.Join(f.dir, "expunge.db"), []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.Now = func() time.Time { return f.now }
	f.Store = s
	return f
}

func (f *fixture) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) is(err, want error) {
	f.t.Helper()
	if !errors.Is(err, want) {
		f.t.Fatalf("got %v, want %v", err, want)
	}
}

// link returns the secret of the confirmation link a compose function saw.
func link(secret *string) Compose {
	return func(_ *Run, s string) Message {
		if s != "" {
			*secret = s
		}
		return Message{Subject: "Subject", Text: "Text", HTML: "<p>Text</p>"}
	}
}

var plain = link(new(string))

func details(email string) person.Details {
	name, _, _ := strings.Cut(email, "@")
	return person.Details{FirstName: strings.ToUpper(name[:1]) + name[1:], LastName: "Test-Surname", Country: "DE", Email: email, Street: "Secret Street 1"}
}

// form lets somebody open their link and fill in the form.
func (f *fixture) form(email string, dry bool) *Run {
	f.t.Helper()
	tok, err := f.CreateToken(f.ctx, "for "+email)
	f.ok(err)
	session, err := f.Login(f.ctx, tok.Link)
	f.ok(err)
	f.ok(f.SaveDetails(f.ctx, tok.ID, details(email), dry))
	r, err := f.Session(f.ctx, session)
	f.ok(err)
	return r
}

// draft does everything up to the link in the confirmation email.
func (f *fixture) draft(email string, dry bool) (id, secret string) {
	f.t.Helper()
	r := f.form(email, dry)
	f.ok(f.Sign(f.ctx, r.ID, "A Test", "I authorize.", false, dry, link(&secret)))
	return r.ID, secret
}

// queued takes somebody all the way into the queue.
func (f *fixture) queued(email string, us bool) string {
	f.t.Helper()
	r, secret := f.form(email, false), ""
	if us {
		f.ok(f.ChooseUS(f.ctx, r.ID, true))
	}
	f.ok(f.Sign(f.ctx, r.ID, "A Test", "I authorize.", us, false, link(&secret)))
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
	f.now = f.now.Add(time.Second)
	return r.ID
}

func list(n int, region string) []brokers.Broker {
	var out []brokers.Broker
	for i := range n {
		out = append(out, brokers.Broker{ID: fmt.Sprintf("%s-%03d", region, i), Name: fmt.Sprintf("Broker %d", i), Email: fmt.Sprintf("privacy@%s%d.example", region, i), Region: region})
	}
	return out
}

func (f *fixture) promote(max, n int) *Run {
	f.t.Helper()
	r, err := f.Promote(f.ctx, max, false, func(*Run) []brokers.Broker { return list(n, "eu") }, plain)
	f.ok(err)
	return r
}

func (f *fixture) state(id string) State {
	f.t.Helper()
	r, err := f.Run(f.ctx, id)
	f.ok(err)
	return r.State
}

var wide = Limits{PerPerson: 1000, Total: 1000}

// all is every file of the database.
func (f *fixture) all() []byte {
	f.t.Helper()
	files, err := filepath.Glob(filepath.Join(f.dir, "*"))
	f.ok(err)
	var out []byte
	for _, name := range files {
		content, err := os.ReadFile(name)
		f.ok(err)
		out = append(out, content...)
	}
	return out
}

func TestLink(t *testing.T) {
	f := open(t)
	tok, err := f.CreateToken(f.ctx, "Alice")
	f.ok(err)
	other, err := f.CreateToken(f.ctx, "Bob")
	f.ok(err)
	if len(tok.Link) != 26 || tok.Link == other.Link {
		t.Errorf("link %q doesn't have 26 characters (130 bits), or both are the same", tok.Link)
	}
	if bytes.Contains(f.all(), []byte(tok.Link)) || !bytes.Contains(f.all(), []byte(tok.ID)) {
		t.Error("the link itself is stored, or the test looks in the wrong place")
	}
	for _, wrong := range []string{"", "nonsense", tok.Link[:25], "https://x.example/t/"} {
		_, err := f.Login(f.ctx, wrong)
		f.is(err, ErrToken)
	}

	// Opening it doesn't change anything, because messengers and scanners do
	// that too.
	for range 3 {
		s, err := f.Login(f.ctx, tok.Link)
		f.ok(err)
		r, err := f.Session(f.ctx, s)
		f.ok(err)
		if r.ID != "" || r.State != StateDraft || r.Token != tok.ID || r.Link != tok.Link {
			t.Errorf("before anything is entered: %+v", r)
		}
	}
	if runs, _ := f.Runs(f.ctx); len(runs) != 0 {
		t.Errorf("%d runs", len(runs))
	}

	// The first details begin the run, and the link leads there for years, in
	// every form in which people pass it on.
	f.ok(f.SaveDetails(f.ctx, tok.ID, details("alice@private.example"), false))
	for _, form := range []string{tok.Link, " " + strings.ToLower(tok.Link[:13]+"-"+tok.Link[13:]) + "\n", strings.NewReplacer("O", "0", "I", "1", "B", "8").Replace(tok.Link), "Look: https://expunge.example.com/t/" + tok.Link + " !"} {
		f.now = f.now.Add(365 * 24 * time.Hour)
		f.ok(f.Tidy(f.ctx))
		s, err := f.Login(f.ctx, form)
		f.ok(err)
		if r, err := f.Session(f.ctx, s); err != nil || r.Details.FirstName != "Alice" || r.Link != tok.Link {
			t.Errorf("%q leads to %+v, %v", form, r, err)
		}
	}
	if all, err := f.Tokens(f.ctx); err != nil || len(all) != 2 || all[0].Status() != "used" || all[1].Status() != "new" || all[0].Link != tok.Link {
		t.Errorf("links: %+v, %v", all, err)
	}

	// A new link ends the old one, also where somebody is logged in.
	s1, err := f.Login(f.ctx, tok.Link)
	f.ok(err)
	again, err := f.ReplaceToken(f.ctx, tok.ID)
	f.ok(err)
	if again.Link == tok.Link || again.Label != "Alice" {
		t.Errorf("the new link: %+v", again)
	}
	_, err = f.Session(f.ctx, s1)
	f.is(err, ErrNotFound)
	_, err = f.Login(f.ctx, tok.Link)
	f.is(err, ErrToken)
	s2, err := f.Login(f.ctx, again.Link)
	f.ok(err)

	f.ok(f.RevokeToken(f.ctx, tok.ID))
	_, err = f.Session(f.ctx, s2)
	f.is(err, ErrNotFound)
	_, err = f.Login(f.ctx, again.Link)
	f.is(err, ErrToken)
	f.is(f.RevokeToken(f.ctx, tok.ID), ErrNotFound)
	third, err := f.ReplaceToken(f.ctx, tok.ID) // changed their mind
	f.ok(err)
	s3, err := f.Login(f.ctx, third.Link)
	f.ok(err)
	if r, err := f.Session(f.ctx, s3); err != nil || r.Details.FirstName != "Alice" {
		t.Errorf("the third link leads to %+v, %v", r, err)
	}
	_, err = f.ReplaceToken(f.ctx, "nobody")
	f.is(err, ErrNotFound)

	f.now = f.now.Add(sessionLife)
	_, err = f.Session(f.ctx, s3)
	f.is(err, ErrNotFound)

	// An invitation can be taken back as long as nobody has used it.
	f.is(f.RemoveToken(f.ctx, tok.ID), ErrState)
	s4, err := f.Login(f.ctx, other.Link)
	f.ok(err)
	f.ok(f.RemoveToken(f.ctx, other.ID))
	_, err = f.Session(f.ctx, s4)
	f.is(err, ErrNotFound)
	_, err = f.Login(f.ctx, other.Link)
	f.is(err, ErrToken)
	f.is(f.RemoveToken(f.ctx, other.ID), ErrState)
	f.is(f.SaveDetails(f.ctx, other.ID, details("bob@private.example"), false), ErrState)
	if all, err := f.Tokens(f.ctx); err != nil || len(all) != 1 || all[0].ID != tok.ID {
		t.Errorf("links: %+v, %v", all, err)
	}
}

// Whoever had the old link may have sent the confirmation email to an address
// of their own. A new link has to end that too.
func TestNewLinkEndsTheConfirmation(t *testing.T) {
	for name, end := range map[string]func(*fixture, string) error{
		"replaced": func(f *fixture, id string) error { _, err := f.ReplaceToken(f.ctx, id); return err },
		"stopped":  func(f *fixture, id string) error { return f.RevokeToken(f.ctx, id) },
	} {
		t.Run(name, func(t *testing.T) {
			f := open(t)
			id, secret := f.draft("stranger@private.example", false)
			r, err := f.Run(f.ctx, id)
			f.ok(err)
			f.ok(end(f, r.Token))
			_, err = f.Confirmation(f.ctx, secret)
			f.is(err, ErrNotFound)
			_, err = f.ConfirmEmail(f.ctx, secret)
			f.is(err, ErrNotFound)
			if _, err := f.DueMail(f.ctx); !errors.Is(err, ErrNotFound) {
				t.Errorf("an email with a dead link would go out: %v", err)
			}
			if f.state(id) != StateDraft {
				t.Errorf("the run is %s", f.state(id))
			}

			// The right person goes on with the new link.
			_, err = f.ReplaceToken(f.ctx, r.Token)
			f.ok(err)
			f.now = f.now.Add(2 * time.Minute)
			f.ok(f.ChangeEmail(f.ctx, id, "alice@private.example", link(&secret)))
			r, err = f.ConfirmEmail(f.ctx, secret)
			f.ok(err)
			if r.State != StateQueued || !r.Replaced {
				t.Errorf("after confirming: %+v", r)
			}

			// A run that has begun goes on, with its emails.
			_, err = f.ReplaceToken(f.ctx, r.Token)
			f.ok(err)
			if got := f.promote(2, 3); got == nil || got.ID != id {
				t.Errorf("a new link stops the run: %+v", got)
			}
			if m, err := f.DueMail(f.ctx); err != nil || m.RunID != id {
				t.Errorf("the next email is %+v, %v", m, err)
			}
		})
	}
}

// With another EXPUNGE_SECRET nothing old may work, and everything new must.
func TestNewSecret(t *testing.T) {
	f := open(t)
	r := f.form("alice@private.example", false)
	session, err := f.Login(f.ctx, r.Link)
	f.ok(err)
	f.ok(f.OpenSetup(f.ctx))
	admin, err := f.CreateAdmin(f.ctx, "correct horse")
	f.ok(err)
	reopen := func(secret string) *Store {
		s, err := Open(filepath.Join(f.dir, "expunge.db"), []byte(secret))
		f.ok(err)
		t.Cleanup(func() { _ = s.Close() })
		s.Now = f.Now
		return s
	}
	same := reopen(string(f.secret))
	if v, _ := same.Meta(f.ctx, MetaNewSecret); v != "" {
		t.Error("the same secret counts as a new one")
	}
	_, err = same.Session(f.ctx, session)
	f.ok(err)

	s := reopen("another-secret-another-secret-12")
	if v, _ := s.Meta(f.ctx, MetaNewSecret); v == "" {
		t.Error("nobody learns that the links have changed")
	}
	_, err = s.Session(f.ctx, session)
	f.is(err, ErrNotFound)
	if ok, _ := s.AdminSession(f.ctx, admin); ok {
		t.Error("the admin is still logged in")
	}
	if exists, _, _ := s.Admin(f.ctx); exists {
		t.Error("there is a password that can't be right")
	}
	_, err = s.Login(f.ctx, r.Link)
	f.is(err, ErrToken)
	all, err := s.Tokens(f.ctx)
	f.ok(err)
	next, err := s.Login(f.ctx, all[0].Link)
	f.ok(err)
	if got, err := s.Session(f.ctx, next); err != nil || got.ID != r.ID {
		t.Errorf("the new link leads to %+v, %v", got, err)
	}
}

// The first promise of the plan: without a confirmed address and a signature
// nobody gets into the queue, no matter what the code above tries.
func TestNothingWithoutConsent(t *testing.T) {
	f := open(t)
	for _, columns := range []string{``, `email_confirmed_at = 1, `, `signed_at = 1, signed_name = 'A', authorization_text = 'I', `} {
		r := f.form("alice@private.example", false)
		for _, state := range []State{StateQueued, StateSending, StateWaiting, StateComplete} {
			if _, err := f.db.Exec(`UPDATE runs SET `+columns+`state = ? WHERE id = ?`, string(state), r.ID); err == nil {
				t.Fatalf("the database accepts %s with only %q", state, columns)
			}
		}
	}

	r := f.form("alice@private.example", false)
	id := r.ID
	var secret string
	f.is(f.Sign(f.ctx, id, "A Test", "I authorize.", true, false, plain), ErrState) // the text names another choice than the stored one
	f.ok(f.ChooseUS(f.ctx, id, true))
	f.is(f.Sign(f.ctx, id, "A Test", "I authorize.", false, false, plain), ErrState)
	f.ok(f.ChooseUS(f.ctx, id, false))
	f.ok(f.Sign(f.ctx, id, "A Test", "I authorize.", false, false, link(&secret)))
	if got, _ := f.Run(f.ctx, id); got.State != StateDraft || got.Editable() || !got.Unconfirmed() {
		t.Errorf("signed: %+v", got)
	}
	f.is(f.Sign(f.ctx, id, "A Test", "I authorize.", false, false, plain), ErrState)
	f.is(f.ChooseUS(f.ctx, id, true), ErrState)
	f.is(f.SaveDetails(f.ctx, r.Token, details("other@private.example"), false), ErrState)
	if r := f.promote(2, 3); r != nil {
		t.Fatalf("%s started", r.ID)
	}
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
	if f.state(id) != StateQueued {
		t.Error("confirmed but not queued")
	}

	// A request can't be marked as going out while its run isn't sending.
	if _, err := f.db.Exec(`INSERT INTO requests (run_id, broker_id, position, name, website, opt_out_url, domains, us) VALUES (?, 'x', 0, 'X', '', '', '', 0)`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE requests SET state = 'sending' WHERE broker_id = 'x'`); err == nil {
		t.Error("the database lets a request go out for a run that is only queued")
	}
	_, err = f.Claim(f.ctx, id, wide)
	f.is(err, ErrState)
}

func TestConfirmationLink(t *testing.T) {
	f := open(t)
	id, first := f.draft("alcie@private.example", false)

	var second, third string
	f.is(f.ResendConfirmation(f.ctx, id, plain), ErrTooMany) // too soon
	f.ok(f.ChangeEmail(f.ctx, id, "alice@private.example", link(&second)))
	_, err := f.ConfirmEmail(f.ctx, first) // went to the mistyped address
	f.is(err, ErrNotFound)
	f.is(f.ChangeEmail(f.ctx, id, "Alice@private.example", plain), ErrTooMany) // the same one
	_, err = f.Confirmation(f.ctx, second)
	f.ok(err)

	f.now = f.now.Add(49 * time.Hour)
	_, err = f.ConfirmEmail(f.ctx, second)
	f.is(err, ErrNotFound)
	f.ok(f.ResendConfirmation(f.ctx, id, link(&third)))

	r, err := f.Confirmation(f.ctx, third) // a scanner opens the link
	f.ok(err)
	if !r.ConfirmedAt.IsZero() || r.State != StateDraft {
		t.Error("only looking at the link confirms the address")
	}
	for range 2 { // pressing twice is fine
		r, err = f.ConfirmEmail(f.ctx, third)
		f.ok(err)
		f.now = f.now.Add(time.Minute)
	}
	if r.ID != id || r.State != StateQueued || r.Details.Email != "Alice@private.example" || !r.QueuedAt.Equal(r.ConfirmedAt) {
		t.Errorf("confirmed %+v", r)
	}
	f.is(f.ResendConfirmation(f.ctx, id, plain), ErrState)
	f.is(f.ChangeEmail(f.ctx, id, "bob@private.example", plain), ErrState)
	f.is(f.StartOver(f.ctx, id), ErrState)

	// Nobody can use the form to flood an address.
	id, _ = f.draft("bob@private.example", false)
	bob, err := f.Run(f.ctx, id)
	f.ok(err)
	sent := 1
	for range 20 {
		f.now = f.now.Add(2 * time.Minute)
		if err := f.ResendConfirmation(f.ctx, id, plain); err == nil {
			sent++
		} else {
			f.is(err, ErrTooMany)
		}
		f.ok(f.StartOver(f.ctx, id))
		f.ok(f.SaveDetails(f.ctx, bob.Token, details("bob@private.example"), false))
		if err := f.Sign(f.ctx, id, "Bob", "I authorize.", false, false, plain); err == nil {
			sent++
		} else {
			f.is(err, ErrTooMany)
			if r, _ := f.Run(f.ctx, id); !r.Unconfirmed() {
				t.Fatal("the signature is lost because of the limit")
			}
		}
	}
	if sent != 5 {
		t.Errorf("%d confirmation emails in 40 minutes, want 5", sent)
	}

	// Then even a corrected address has to wait, but it isn't forgotten, and
	// the mistyped one can't confirm anything any more.
	id, _ = f.draft("carol@private.example", false)
	var wrong string
	for i := range 4 {
		f.ok(f.ChangeEmail(f.ctx, id, fmt.Sprintf("crol%d@private.example", i), link(&wrong)))
	}
	f.is(f.ChangeEmail(f.ctx, id, "carol@private.example", plain), ErrTooMany)
	if r, _ := f.Run(f.ctx, id); r.Details.Email != "carol@private.example" || !r.Unconfirmed() {
		t.Errorf("the corrected address is lost: %+v", r)
	}
	_, err = f.ConfirmEmail(f.ctx, wrong)
	f.is(err, ErrNotFound)
	for m, err := f.DueMail(f.ctx); err == nil; m, err = f.DueMail(f.ctx) {
		if strings.HasPrefix(m.To, "crol") {
			t.Errorf("an email still goes to %s", m.To)
		}
		f.ok(f.MailSent(f.ctx, m.ID))
	}
	f.now = f.now.Add(25 * time.Hour)
	f.ok(f.ResendConfirmation(f.ctx, id, link(&third)))
	_, err = f.ConfirmEmail(f.ctx, third)
	f.ok(err)
}

func TestOnePersonOneRun(t *testing.T) {
	f := open(t)
	f.queued("alice@private.example", false)
	_, secret := f.draft("Alice@Private.example", false)
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.is(err, ErrEmailBusy)
	_, secret = f.draft("alice@private.example", true) // a test run doesn't write to anyone
	_, err = f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
}

func TestQueue(t *testing.T) {
	f := open(t)
	a, b, c, d := f.queued("alice@private.example", false), f.queued("bob@private.example", false), f.queued("carol@private.example", false), f.queued("dave@private.example", false)

	if r := f.promote(2, 1); r == nil || r.ID != a {
		t.Fatalf("started %v first", r)
	}
	if r := f.promote(2, 1); r == nil || r.ID != b {
		t.Fatalf("started %v second", r)
	}
	if r := f.promote(2, 1); r != nil {
		t.Fatalf("%s started without a free slot", r.ID)
	}
	for i, id := range []string{c, d} {
		if pos, err := f.QueuePosition(f.ctx, id); err != nil || pos != i+1 {
			t.Errorf("position %d, %v, want %d", pos, err, i+1)
		}
	}
	// Only those who really wait hear about the queue, and only once.
	var told []string
	for range 2 {
		f.ok(f.NotifyQueued(f.ctx, func(r *Run, pos int) Message {
			told = append(told, fmt.Sprint(r.Details.FirstName, pos))
			return Message{Subject: "s", Text: "t"}
		}))
	}
	if strings.Join(told, " ") != "Carol1 Dave2" {
		t.Errorf("queue emails: %v", told)
	}

	// Changing the choice in the queue needs a new signature and keeps the place.
	f.ok(f.ChangeUS(f.ctx, c, "Carol", "I authorize, US included.", true))
	if pos, _ := f.QueuePosition(f.ctx, c); pos != 1 {
		t.Errorf("place after the change: %d", pos)
	}
	f.is(f.ChangeUS(f.ctx, a, "Alice", "too late", true), ErrState)

	// The slot is free as soon as the last request is out.
	q, err := f.Claim(f.ctx, a, wide)
	f.ok(err)
	if done, err := f.FinishSending(f.ctx, a); err != nil || done {
		t.Fatalf("finished with a request under way: %v, %v", done, err)
	}
	f.ok(f.Settle(f.ctx, a, q.BrokerID, Outcome{State: RequestSent, MessageID: "<1@x>"}))
	done, err := f.FinishSending(f.ctx, a)
	f.ok(err)
	if r, _ := f.Run(f.ctx, a); !done || r.State != StateWaiting || !r.SentAt.Equal(f.now) {
		t.Errorf("after the last request: %v, %+v", done, r)
	}
	if r := f.promote(2, 1); r == nil || r.ID != c || !r.US {
		t.Fatalf("next is %v, want Carol", r)
	}
	// Leaving the queue lets the next one move up.
	f.ok(f.Cancel(f.ctx, b))
	if r := f.promote(2, 1); r == nil || r.ID != d {
		t.Fatalf("next is %v, want Dave", r)
	}
}

// While only dry runs are allowed, real runs stand still but dry runs don't.
func TestDryOnly(t *testing.T) {
	f := open(t)
	f.queued("alice@private.example", false)
	f.promote(1, 5)
	waiting := f.queued("bob@private.example", false)
	dry, secret := f.draft("carol@private.example", true)
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.ok(err)

	r, err := f.Promote(f.ctx, 1, true, func(*Run) []brokers.Broker { return list(3, "eu") }, plain)
	f.ok(err)
	if r == nil || r.ID != dry {
		t.Fatalf("started %+v, want the dry run", r)
	}
	if f.state(waiting) != StateQueued {
		t.Error("a real run started")
	}
	_, err = f.Claim(f.ctx, dry, wide)
	if err == nil {
		t.Fatal("a broker email was claimed for a dry run")
	}
	f.ok(f.SimulateSending(f.ctx, dry, []string{"eu-000", "eu-002"}))
	if p, _ := f.Progress(f.ctx, dry); p != (Progress{Total: 3, Done: 2}) {
		t.Errorf("progress %+v", p)
	}
	mails, err := f.ShownMail(f.ctx, dry)
	f.ok(err)
	if len(mails) != 2 || mails[0].Kind != KindStarted || mails[1].Kind != KindConfirm {
		t.Errorf("shown emails: %+v", mails)
	}
	for {
		m, err := f.DueMail(f.ctx)
		if errors.Is(err, ErrNotFound) {
			break
		}
		f.ok(err)
		if m.RunID == dry {
			t.Error("a dry run's email would really be sent")
		}
		f.ok(f.MailSent(f.ctx, m.ID))
	}
}

func (f *fixture) send(id string, l Limits) (*Request, error) {
	q, err := f.Claim(f.ctx, id, l)
	if err != nil {
		return nil, err
	}
	return q, f.Settle(f.ctx, id, q.BrokerID, Outcome{State: RequestSent, MessageID: "<" + q.BrokerID + "." + id + "@test>"})
}

// No window of 24 hours, wherever it starts, may hold more emails than
// allowed, for one person or in total.
func TestLimits(t *testing.T) {
	f := open(t)
	a, b := f.queued("alice@private.example", false), f.queued("bob@private.example", false)
	f.promote(2, 700)
	f.promote(2, 700)
	l := Limits{PerPerson: 200, Total: 300}

	type email struct {
		who string
		at  time.Time
	}
	var sent []email
	blocked := map[error]int{}
	for i := range 20000 { // eight days, an attempt every 35 seconds, uneven
		f.now = f.now.Add(35 * time.Second)
		who := []string{a, b, a}[i%3]
		switch q, err := f.send(who, l); {
		case err == nil && q != nil:
			sent = append(sent, email{who, f.now})
		case errors.Is(err, ErrPersonLimit), errors.Is(err, ErrTotalLimit), errors.Is(err, ErrNothingDue):
			blocked[err]++
		default:
			t.Fatal(err)
		}
	}
	if len(sent) != 1400 || blocked[ErrPersonLimit] == 0 || blocked[ErrTotalLimit] == 0 {
		t.Fatalf("sent %d, blocked %v: the test doesn't reach both limits", len(sent), blocked)
	}
	maxTotal, maxPerson := 0, 0
	for i := range sent {
		per, total := map[string]int{}, 0
		for j := i; j < len(sent) && sent[j].at.Sub(sent[i].at) < 24*time.Hour; j++ {
			total++
			per[sent[j].who]++
		}
		maxTotal, maxPerson = max(maxTotal, total), max(maxPerson, per[a], per[b])
	}
	if maxTotal != 300 || maxPerson != 200 {
		t.Errorf("busiest 24 hours: %d in total, %d for one person", maxTotal, maxPerson)
	}
}

// Deleting everything and coming back with a new token doesn't reset the
// limit, and nothing but a day's hash is needed for that.
func TestLimitSurvivesDeletion(t *testing.T) {
	f := open(t)
	l := Limits{PerPerson: 3, Total: 100}
	a := f.queued("alice@private.example", false)
	f.promote(2, 10)
	for range 3 {
		_, err := f.send(a, l)
		f.ok(err)
	}
	f.ok(f.Delete(f.ctx, a))
	f.ok(f.PurgeDone(f.ctx, a))

	again := f.queued("Alice@private.example", false)
	f.promote(2, 10)
	_, err := f.send(again, l)
	f.is(err, ErrPersonLimit)
	if n, _ := f.Recent(f.ctx); n != 3 {
		t.Errorf("%d emails in the last day, want 3", n)
	}

	f.now = f.now.Add(24 * time.Hour)
	f.ok(f.Tidy(f.ctx))
	var hashes int
	f.ok(f.db.QueryRow(`SELECT count(*) FROM contacts WHERE person IS NOT NULL`).Scan(&hashes))
	if hashes != 0 {
		t.Errorf("%d hashes are kept for longer than a day", hashes)
	}
	_, err = f.send(again, l)
	f.ok(err)
}

func TestClaim(t *testing.T) {
	f := open(t)
	id := f.queued("alice@private.example", false)
	f.promote(2, 3)

	q1, err := f.Claim(f.ctx, id, wide)
	f.ok(err)
	inFlight, err := f.InFlight(f.ctx) // what a restart finds
	f.ok(err)
	if len(inFlight) != 1 || inFlight[0].BrokerID != q1.BrokerID {
		t.Fatalf("in flight: %+v", inFlight)
	}
	q2, err := f.Claim(f.ctx, id, wide)
	f.ok(err)
	if q2.BrokerID == q1.BrokerID {
		t.Fatal("the same broker was claimed twice")
	}
	f.ok(f.Settle(f.ctx, id, q1.BrokerID, Outcome{State: RequestSent, MessageID: "<1@test>"}))
	f.is(f.Settle(f.ctx, id, q1.BrokerID, Outcome{State: RequestPlanned}), ErrState)
	for _, from := range []RequestState{RequestSent, RequestUnconfirmed, RequestFailed} {
		if _, err := f.db.Exec(`UPDATE requests SET state = ? WHERE broker_id = ?`, string(from), q1.BrokerID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(`UPDATE requests SET state = 'sending' WHERE broker_id = ?`, q1.BrokerID); err == nil {
			t.Errorf("the database lets a broker be contacted again after %s", from)
		}
	}

	// An email that never left doesn't count as an attempt or for the limit.
	f.ok(f.Settle(f.ctx, id, q2.BrokerID, Outcome{State: RequestPlanned, Untouched: true, RetryAt: f.now.Add(time.Hour)}))
	if n, _ := f.Recent(f.ctx); n != 1 {
		t.Errorf("%d emails counted, want 1", n)
	}
	q3, err := f.Claim(f.ctx, id, wide)
	f.ok(err)
	f.ok(f.Settle(f.ctx, id, q3.BrokerID, Outcome{State: RequestFailed}))
	_, err = f.Claim(f.ctx, id, wide)
	f.is(err, ErrNothingDue)
	f.now = f.now.Add(time.Hour)
	q4, err := f.Claim(f.ctx, id, wide)
	f.ok(err)
	if q4.BrokerID != q2.BrokerID || q4.Tries != 1 {
		t.Errorf("retried %s at attempt %d", q4.BrokerID, q4.Tries)
	}
	if p, _ := f.Progress(f.ctx, id); p.Total != 3 || p.Done != 2 {
		t.Errorf("progress %+v", p)
	}
}

// The daily limit rises from the first email that has really left. Nothing has
// if the mail server can't be reached, for example.
func TestFirstRequest(t *testing.T) {
	f := open(t)
	id := f.queued("alice@private.example", false)
	f.promote(2, 3)
	for range 2 {
		q, err := f.Claim(f.ctx, id, wide)
		f.ok(err)
		f.ok(f.Settle(f.ctx, id, q.BrokerID, Outcome{State: RequestPlanned, Untouched: true}))
		if at, err := f.MetaTime(f.ctx, MetaFirstRequest); err != nil || !at.IsZero() {
			t.Fatalf("an email that never left was the first one: %v, %v", at, err)
		}
		f.now = f.now.Add(8 * 24 * time.Hour)
	}
	first := f.now
	for range 2 {
		_, err := f.send(id, wide)
		f.ok(err)
		f.now = f.now.Add(time.Hour)
	}
	if at, err := f.MetaTime(f.ctx, MetaFirstRequest); err != nil || !at.Equal(first) {
		t.Errorf("the first email was at %v, want %v, %v", at, first, err)
	}
}

func TestUSNeedsTheChoice(t *testing.T) {
	f := open(t)
	id := f.queued("alice@private.example", false)
	// a bug that plans US companies anyway
	_, err := f.Promote(f.ctx, 2, false, func(*Run) []brokers.Broker { return list(1, "us") }, plain)
	f.ok(err)
	if _, err := f.Claim(f.ctx, id, wide); err == nil || !strings.Contains(err.Error(), "did not choose US companies") {
		t.Errorf("claiming a US company without the choice: %v", err)
	}
	id = f.queued("bob@private.example", true)
	_, err = f.Promote(f.ctx, 2, false, func(*Run) []brokers.Broker { return list(1, "us") }, plain)
	f.ok(err)
	_, err = f.Claim(f.ctx, id, wide)
	f.ok(err)
}

func TestComplete(t *testing.T) {
	f := open(t)
	id := f.queued("alice@private.example", false)
	f.promote(2, 2)
	for range 2 {
		_, err := f.send(id, wide)
		f.ok(err)
	}
	bad := Totals{Contacted: 2, Deleted: 1}
	f.is(f.Complete(f.ctx, id, bad, plain), ErrState) // still sending
	_, err := f.FinishSending(f.ctx, id)
	f.ok(err)
	if err := f.Complete(f.ctx, id, bad, plain); err == nil {
		t.Error("the database accepts groups that don't add up")
	}
	if f.state(id) != StateWaiting {
		t.Error("the failed summary still ended the run")
	}
	f.ok(f.Complete(f.ctx, id, Totals{Contacted: 2, Deleted: 1, NoResponse: 1}, plain))
	f.is(f.Complete(f.ctx, id, Totals{}, plain), ErrState)
	if got, err := f.AllTotals(f.ctx); err != nil || got != (Totals{Runs: 1, Contacted: 2, Deleted: 1, NoResponse: 1}) {
		t.Errorf("totals %+v, %v", got, err)
	}

	f.now = f.now.Add(30*24*time.Hour - time.Second)
	if ids, _ := f.Expired(f.ctx, 30*24*time.Hour); len(ids) != 0 {
		t.Errorf("expired too early: %v", ids)
	}
	f.now = f.now.Add(time.Second)
	if ids, _ := f.Expired(f.ctx, 30*24*time.Hour); len(ids) != 1 || ids[0] != id {
		t.Errorf("expired after 30 days: %v", ids)
	}
}

// After a deletion neither the database file nor its log may contain anything
// about the person.
func TestDelete(t *testing.T) {
	f := open(t)
	id := f.queued("alice@private.example", false)
	other := f.queued("bob@private.example", false)
	f.promote(2, 3)
	f.promote(2, 3)
	_, err := f.send(id, wide)
	f.ok(err)
	r, err := f.Run(f.ctx, id)
	f.ok(err)
	f.ok(f.SaveReplies(f.ctx, id, []Reply{{BrokerID: "eu-000", Result: "deleted", ResultURL: "https://eu0.example/alice"}}))
	if m, err := f.DueMail(f.ctx); err != nil || m.Tag != r.Tag {
		t.Fatalf("due mail %+v, %v", m, err)
	} else {
		f.ok(f.MailSent(f.ctx, m.ID))
	}

	f.ok(f.Delete(f.ctx, id))
	f.is(f.Delete(f.ctx, id), ErrState)
	_, err = f.Claim(f.ctx, id, wide)
	f.is(err, ErrState) // stopped at once
	purges, err := f.Purges(f.ctx)
	f.ok(err)
	if len(purges) != 1 || purges[0].RunID != id || purges[0].Tag != r.Tag || !purges[0].Mailed || purges[0].Emails[0] != "alice@private.example" {
		t.Fatalf("purges %+v", purges)
	}
	f.ok(f.PurgeDone(f.ctx, id))
	if f.state(id) != StateDeleted || f.state(other) != StateSending {
		t.Error("wrong run deleted")
	}
	if tokens, _ := f.Tokens(f.ctx); len(tokens) != 1 || tokens[0].Label != "for bob@private.example" {
		t.Errorf("tokens left: %+v", tokens)
	}
	// Her link still works, but only to say that everything is gone.
	session, err := f.Login(f.ctx, r.Link)
	f.ok(err)
	if r, err = f.Session(f.ctx, session); err != nil || r.State != StateDeleted || !r.DeletedAt.Equal(f.now) || r.Details.FirstName != "" || !r.CreatedAt.IsZero() {
		t.Errorf("the link of somebody who is deleted leads to %+v, %v", r, err)
	}

	files, _ := filepath.Glob(filepath.Join(f.dir, "*"))
	for _, name := range files {
		content, err := os.ReadFile(name)
		f.ok(err)
		for _, secret := range []string{"alice", "Alice", "ALICE"} {
			if bytes.Contains(content, []byte(secret)) {
				t.Errorf("%s still contains %q", filepath.Base(name), secret)
			}
		}
		if filepath.Ext(name) == ".db" && !bytes.Contains(content, []byte("bob@private.example")) {
			t.Error("the search can't find what is still there, so it proves nothing")
		}
	}
}

func TestDirectory(t *testing.T) {
	f := open(t)
	a, b, c := f.queued("alice@private.example", false), f.queued("bob@private.example", false), f.queued("carol@private.example", false)
	for range 3 {
		f.promote(3, 4)
	}
	for id, n := range map[string]int{a: 4, b: 1, c: 2} {
		for range n {
			_, err := f.send(id, wide)
			f.ok(err)
		}
	}
	ra, _ := f.Run(f.ctx, a)
	rc, _ := f.Run(f.ctx, c)
	f.ok(f.Delete(f.ctx, c))
	f.ok(f.PurgeDone(f.ctx, c))

	d, err := f.Directory(f.ctx, func(id string) []string { return []string{"eu" + strings.TrimLeft(id[3:], "0") + ".example"} })
	f.ok(err)
	if d.Tags[ra.Tag] != a {
		t.Errorf("Alice's tag leads to %q", d.Tags[ra.Tag])
	}
	if run, known := d.Tags[rc.Tag]; !known || run != "" {
		t.Errorf("the deleted tag leads to %q, %v", run, known)
	}
	if d.MessageIDs["eu-000."+a+"@test"] != a || d.MessageIDs["eu-000."+b+"@test"] != b {
		t.Errorf("message ids: %v", d.MessageIDs)
	}
	for from, want := range map[string]string{
		"privacy@eu0.example": "", // Alice and Bob
		"eu1.example":         "", // Alice and Carol, who is deleted
		"privacy@eu2.example": a,
		"eu2.example":         a,
	} {
		if got, known := d.Senders[from]; !known || got != want {
			t.Errorf("mail from %s belongs to %q (known: %v), want %q", from, got, known, want)
		}
	}
}

// Some companies on the list share an address or a domain. Only answers from
// there are unclear, not those from an address that one of them has alone.
func TestDirectoryWithASharedSender(t *testing.T) {
	f := open(t)
	runs := map[string]string{}
	for _, name := range []string{"first", "second"} {
		runs[name] = f.queued(name+"@private.example", false)
		_, err := f.Promote(f.ctx, 2, false, func(*Run) []brokers.Broker {
			return []brokers.Broker{{ID: name, Name: name, Email: "privacy@shared.example", Website: "https://" + name + ".example", Region: "eu"}}
		}, plain)
		f.ok(err)
		_, err = f.send(runs[name], wide)
		f.ok(err)
	}
	d, err := f.Directory(f.ctx, func(string) []string { return nil })
	f.ok(err)
	for from, want := range map[string]string{
		"privacy@shared.example": "", "shared.example": "", "first.example": runs["first"], "second.example": runs["second"],
	} {
		if got, known := d.Senders[from]; !known || got != want {
			t.Errorf("mail from %s belongs to %q (known: %v), want %q", from, got, known, want)
		}
	}
}

func TestAdminNoticeOnceADay(t *testing.T) {
	f := open(t)
	for range 3 {
		f.ok(f.NotifyAdmin(f.ctx, "you@example.com", "paused", Message{Subject: "Paused", Text: "x"}))
	}
	f.ok(f.NotifyAdmin(f.ctx, "you@example.com", "mailbox", Message{Subject: "Mailbox", Text: "x"}))
	count := func() (n int) {
		f.ok(f.db.QueryRow(`SELECT count(*) FROM outbox WHERE kind = 'admin'`).Scan(&n))
		return n
	}
	if n := count(); n != 2 {
		t.Errorf("%d notices, want 2", n)
	}
	f.now = f.now.Add(25 * time.Hour)
	f.ok(f.NotifyAdmin(f.ctx, "you@example.com", "paused", Message{Subject: "Paused", Text: "x"}))
	if n := count(); n != 3 {
		t.Errorf("%d notices on the next day, want 3", n)
	}
	for range 2 { // some are important every time
		f.ok(f.NotifyAdmin(f.ctx, "you@example.com", "", Message{Subject: "New password", Text: "x"}))
	}
	if n := count(); n != 5 {
		t.Errorf("%d notices, want 5", n)
	}
}

// A form that nobody finished is deleted after a while, but the person is
// still invited.
func TestExpire(t *testing.T) {
	f := open(t)
	draft := f.form("alice@private.example", false)
	session, err := f.Login(f.ctx, draft.Link)
	f.ok(err)
	f.now = f.now.Add(30 * 24 * time.Hour)
	ids, err := f.Expired(f.ctx, 30*24*time.Hour)
	f.ok(err)
	if len(ids) != 1 || ids[0] != draft.ID {
		t.Fatalf("expired: %v", ids)
	}
	f.ok(f.Expire(f.ctx, draft.ID))
	f.ok(f.PurgeDone(f.ctx, draft.ID))
	r, err := f.Session(f.ctx, session)
	f.ok(err)
	if r.ID != "" || r.Details.FirstName != "" || r.Link != draft.Link {
		t.Errorf("after the deletion: %+v", r)
	}
	if bytes.Contains(f.all(), []byte("Alice")) {
		t.Error("the details are still there")
	}
	f.ok(f.SaveDetails(f.ctx, r.Token, details("alice@private.example"), false))
	if all, _ := f.Tokens(f.ctx); len(all) != 1 || all[0].Label != "for alice@private.example" || all[0].RunID == draft.ID {
		t.Errorf("links: %+v", all)
	}
}

// A test run never turns into a real one by itself: nothing but the details is
// taken over.
func TestStartForReal(t *testing.T) {
	f := open(t)
	f.is(f.StartForReal(f.ctx, f.form("bob@private.example", true).ID), ErrState) // can still change everything
	id, secret := f.draft("alice@private.example", true)
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
	_, err = f.Promote(f.ctx, 1, false, func(*Run) []brokers.Broker { return list(2, "eu") }, plain)
	f.ok(err)
	f.ok(f.SimulateSending(f.ctx, id, []string{"eu-000", "eu-001"}))
	_, err = f.FinishSending(f.ctx, id)
	f.ok(err)
	f.ok(f.Complete(f.ctx, id, Totals{}, plain))
	test, err := f.Run(f.ctx, id)
	f.ok(err)
	f.now = f.now.Add(time.Hour)
	f.ok(f.StartForReal(f.ctx, id))
	f.is(f.StartForReal(f.ctx, id), ErrState)

	session, err := f.Login(f.ctx, test.Link)
	f.ok(err)
	r, err := f.Session(f.ctx, session)
	f.ok(err)
	if r.ID == id || r.DryRun || r.State != StateDraft || r.Details.FirstName != "Alice" || r.Editable() || r.Unconfirmed() || !r.ConfirmedAt.IsZero() || r.Tag == test.Tag {
		t.Errorf("the real run: %+v", r)
	}
	if purges, _ := f.Purges(f.ctx); len(purges) != 1 || purges[0].RunID != id {
		t.Errorf("the test run isn't deleted: %+v", purges)
	}
	f.is(f.SaveDetails(f.ctx, r.Token, details("bob@private.example"), false), ErrState)
	_, err = f.ConfirmEmail(f.ctx, secret)
	f.is(err, ErrNotFound)
	f.ok(f.Sign(f.ctx, r.ID, "Alice", "I authorize.", false, false, link(&secret)))
	_, err = f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
	if f.state(r.ID) != StateQueued {
		t.Error("the real run can't start")
	}
	f.is(f.StartForReal(f.ctx, r.ID), ErrState)
}

func TestAdmin(t *testing.T) {
	f := open(t)
	if exists, setup, err := f.Admin(f.ctx); exists || !setup.IsZero() || err != nil {
		t.Errorf("a new database: %v, %v, %v", exists, setup, err)
	}
	_, err := f.CreateAdmin(f.ctx, "too early")
	f.is(err, ErrState)
	_, err = f.LoginAdmin(f.ctx, "")
	f.is(err, ErrPassword)

	f.ok(f.OpenSetup(f.ctx))
	if _, setup, _ := f.Admin(f.ctx); !setup.Equal(f.now.Add(30 * time.Minute)) {
		t.Errorf("the password can be chosen until %v", setup)
	}
	f.now = f.now.Add(30 * time.Minute)
	if _, setup, _ := f.Admin(f.ctx); !setup.IsZero() {
		t.Error("the setup never closes")
	}
	_, err = f.CreateAdmin(f.ctx, "too late")
	f.is(err, ErrState)

	f.ok(f.OpenSetup(f.ctx))
	first, err := f.CreateAdmin(f.ctx, "correct horse")
	f.ok(err)
	_, err = f.CreateAdmin(f.ctx, "somebody else")
	f.is(err, ErrState)
	f.ok(f.OpenSetup(f.ctx)) // the next start
	_, err = f.CreateAdmin(f.ctx, "somebody else")
	f.is(err, ErrState)
	if bytes.Contains(f.all(), []byte("correct horse")) {
		t.Error("the password is stored")
	}

	_, err = f.LoginAdmin(f.ctx, "Correct horse")
	f.is(err, ErrPassword)
	for password, want := range map[string]error{"correct horse": nil, "Correct horse": ErrPassword, "": ErrPassword} {
		if err := f.CheckAdmin(f.ctx, password); !errors.Is(err, want) {
			t.Errorf("%q: %v", password, err)
		}
	}
	second, err := f.LoginAdmin(f.ctx, "correct horse")
	f.ok(err)
	in := func(session string) bool {
		ok, err := f.AdminSession(f.ctx, session)
		f.ok(err)
		return ok
	}
	if !in(first) || !in(second) || in("nonsense") {
		t.Error("wrong sessions")
	}
	f.ok(f.LogoutAdmin(f.ctx, first))
	if in(first) || !in(second) {
		t.Error("logged out the wrong one")
	}
	_, err = f.ChangeAdmin(f.ctx, "wrong", "battery staple")
	f.is(err, ErrPassword)
	third, err := f.ChangeAdmin(f.ctx, "correct horse", "battery staple")
	f.ok(err)
	if in(second) || !in(third) {
		t.Error("another browser stays logged in after a new password")
	}
	_, err = f.LoginAdmin(f.ctx, "correct horse")
	f.is(err, ErrPassword)

	f.now = f.now.Add(adminLife)
	if in(third) {
		t.Error("the admin stays logged in for ever")
	}
	f.ok(f.ResetAdmin(f.ctx))
	_, err = f.CreateAdmin(f.ctx, "forgot it")
	f.ok(err)
	_, err = f.LoginAdmin(f.ctx, "battery staple")
	f.is(err, ErrPassword)

	// Whoever may not choose a password doesn't keep the server busy either.
	defer func(n int) { passwordRounds = n }(passwordRounds)
	passwordRounds = 1 << 40
	refused := make(chan error, 1)
	go func() { _, err := f.CreateAdmin(f.ctx, "somebody else"); refused <- err }()
	select {
	case err := <-refused:
		f.is(err, ErrState)
	case <-time.After(20 * time.Second):
		t.Fatal("the password is hashed although it can't be used")
	}
}

// meanwhile calls f again and again, from several places at once, until the
// returned function is called. That one returns what f has returned.
func meanwhile(f func() (string, error)) (stop func() []string) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	var out []string
	done := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if s, err := f(); err == nil {
					mu.Lock()
					out = append(out, s)
					mu.Unlock()
				}
			}
		})
	}
	return func() []string { close(done); wg.Wait(); return out }
}

// Checking a password or a link takes a moment. If it is replaced in that
// moment, the old one must not get anybody in.
func TestReplacedMeanwhile(t *testing.T) {
	f := open(t)
	defer func(n int) { passwordRounds = n }(passwordRounds)
	passwordRounds = 10_000 // a few milliseconds
	f.ok(f.OpenSetup(f.ctx))
	_, err := f.CreateAdmin(f.ctx, "password 0")
	f.ok(err)
	tries := 0
	for i := range 15 {
		old, next := fmt.Sprint("password ", i), fmt.Sprint("password ", i+1)
		stop := meanwhile(func() (string, error) { return f.LoginAdmin(f.ctx, old) })
		time.Sleep(10 * time.Millisecond)
		mine, err := f.ChangeAdmin(f.ctx, old, next)
		f.ok(err)
		sessions := stop()
		tries += len(sessions)
		for _, s := range sessions {
			if in, err := f.AdminSession(f.ctx, s); in || err != nil {
				t.Fatalf("a login with the old password outlives the new one: %v", err)
			}
		}
		if in, _ := f.AdminSession(f.ctx, mine); !in {
			t.Fatal("the admin is logged out too")
		}
	}

	// "Changing" the password to itself must not undo a reset.
	stop := meanwhile(func() (string, error) { return f.ChangeAdmin(f.ctx, "password 15", "password 15") })
	time.Sleep(10 * time.Millisecond)
	f.ok(f.ResetAdmin(f.ctx))
	tries += len(stop())
	if exists, _, err := f.Admin(f.ctx); exists || err != nil {
		t.Errorf("the old password is back after a reset: %v", err)
	}

	tok, err := f.CreateToken(f.ctx, "Alice")
	f.ok(err)
	for range 15 {
		old := tok.Link
		stop := meanwhile(func() (string, error) { return f.Login(f.ctx, old) })
		time.Sleep(3 * time.Millisecond)
		tok, err = f.ReplaceToken(f.ctx, tok.ID)
		f.ok(err)
		sessions := stop()
		tries += len(sessions)
		for _, s := range sessions {
			if _, err := f.Session(f.ctx, s); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a login with the old link outlives the new one: %v", err)
			}
		}
	}
	if tries < 30 {
		t.Errorf("only %d logins, so this proves nothing", tries)
	}
}

func TestReopen(t *testing.T) {
	f := open(t)
	id := f.queued("alice@private.example", false)
	s, err := Open(filepath.Join(f.dir, "expunge.db"), f.secret)
	f.ok(err)
	defer func() { _ = s.Close() }()
	if r, err := s.Run(f.ctx, id); err != nil || r.State != StateQueued {
		t.Errorf("after reopening: %v, %v", r, err)
	}
	_, err = s.db.Exec(`PRAGMA user_version = 99`)
	f.ok(err)
	if _, err := Open(filepath.Join(f.dir, "expunge.db"), f.secret); err == nil {
		t.Error("a database from a newer version is opened")
	}
}
