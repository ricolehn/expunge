package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// draft logs somebody in and submits their details.
func (f *fixture) draft(email string, dry bool) (id, secret string) {
	f.t.Helper()
	_, token, err := f.CreateToken(f.ctx, "for "+email)
	f.ok(err)
	session, err := f.Login(f.ctx, token, dry)
	f.ok(err)
	r, err := f.Session(f.ctx, session)
	f.ok(err)
	f.ok(f.SaveDetails(f.ctx, r.ID, details(email)))
	f.ok(f.Submit(f.ctx, r.ID, link(&secret)))
	return r.ID, secret
}

// queued takes somebody all the way into the queue.
func (f *fixture) queued(email string, us bool) string {
	f.t.Helper()
	id, secret := f.draft(email, false)
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
	if us {
		f.ok(f.ChooseUS(f.ctx, id, true))
	}
	f.ok(f.Sign(f.ctx, id, "A Test", "I authorize.", us))
	f.now = f.now.Add(time.Second)
	return id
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

func TestToken(t *testing.T) {
	f := open(t)
	tok, secret, err := f.CreateToken(f.ctx, "Alice")
	f.ok(err)
	if len(strings.ReplaceAll(secret, "-", "")) != 26 {
		t.Errorf("token %q doesn't have 26 characters (130 bits)", secret)
	}
	db, _ := os.ReadFile(filepath.Join(f.dir, "expunge.db-wal"))
	if bytes.Contains(db, []byte(secret)) || bytes.Contains(db, []byte(normalToken(secret))) {
		t.Error("the token itself is stored")
	}

	for _, wrong := range []string{"", "nonsense", secret[:len(secret)-1]} {
		_, err := f.Login(f.ctx, wrong, true)
		f.is(err, ErrToken)
	}
	// copied by hand
	s1, err := f.Login(f.ctx, " "+strings.ToLower(strings.ReplaceAll(secret, "-", " "))+"\n", true)
	f.ok(err)
	r1, err := f.Session(f.ctx, s1)
	f.ok(err)
	if !r1.DryRun || r1.State != StateDraft {
		t.Errorf("new run: %+v", r1)
	}

	// The token stays with that person, also long after it would have expired.
	f.now = f.now.Add(60 * 24 * time.Hour)
	s2, err := f.Login(f.ctx, secret, false)
	f.ok(err)
	r2, err := f.Session(f.ctx, s2)
	f.ok(err)
	if r2.ID != r1.ID || !r2.DryRun {
		t.Errorf("second login got run %s, dry run %v", r2.ID, r2.DryRun)
	}
	_, err = f.Session(f.ctx, s1)
	f.is(err, ErrNotFound) // the first login is over by now

	// Somebody loses their token.
	_, again, err := f.ReplaceToken(f.ctx, tok.ID)
	f.ok(err)
	_, err = f.Session(f.ctx, s2)
	f.is(err, ErrNotFound)
	_, err = f.Login(f.ctx, secret, true)
	f.is(err, ErrToken)
	s3, err := f.Login(f.ctx, again, true)
	f.ok(err)
	if r3, err := f.Session(f.ctx, s3); err != nil || r3.ID != r1.ID {
		t.Errorf("the replacement leads to %v, %v", r3, err)
	}

	f.ok(f.RevokeToken(f.ctx, tok.ID))
	_, err = f.Session(f.ctx, s3)
	f.is(err, ErrNotFound)
	_, err = f.Login(f.ctx, again, true)
	f.is(err, ErrToken)
	f.is(f.RevokeToken(f.ctx, tok.ID), ErrNotFound)
}

func TestUnusedTokenExpires(t *testing.T) {
	f := open(t)
	_, secret, err := f.CreateToken(f.ctx, "Bob")
	f.ok(err)
	f.now = f.now.Add(14 * 24 * time.Hour)
	_, err = f.Login(f.ctx, secret, true)
	f.is(err, ErrToken)
	all, err := f.Tokens(f.ctx)
	f.ok(err)
	if len(all) != 1 || all[0].Status(f.now.Add(time.Second)) != "expired" {
		t.Errorf("tokens: %+v", all)
	}
}

// The first promise of the plan: without a confirmed address and a signature
// nobody gets into the queue, no matter what the code above tries.
func TestNothingWithoutConsent(t *testing.T) {
	f := open(t)
	id, secret := f.draft("alice@private.example", false)

	f.is(f.Sign(f.ctx, id, "A Test", "I authorize.", false), ErrState) // not confirmed
	f.is(f.ChooseUS(f.ctx, id, true), ErrState)
	for _, state := range []State{StateQueued, StateSending, StateWaiting, StateComplete} {
		if _, err := f.db.Exec(`UPDATE runs SET state = ? WHERE id = ?`, string(state), id); err == nil {
			t.Fatalf("the database accepts %s without confirmation and signature", state)
		}
	}
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.ok(err)
	if _, err := f.db.Exec(`UPDATE runs SET state = 'queued' WHERE id = ?`, id); err == nil {
		t.Fatal("the database accepts a queued run without a signature")
	}
	if r := f.promote(2, 3); r != nil {
		t.Fatalf("%s started", r.ID)
	}
	f.is(f.Sign(f.ctx, id, "A Test", "I authorize.", true), ErrState) // the text names another choice than the stored one
	f.ok(f.Sign(f.ctx, id, "A Test", "I authorize.", false))
	if f.state(id) != StateQueued {
		t.Error("signed but not queued")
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
	f.now = f.now.Add(2 * time.Minute)
	f.ok(f.ChangeEmail(f.ctx, id, "alice@private.example", link(&second)))
	_, err := f.ConfirmEmail(f.ctx, first) // went to the mistyped address
	f.is(err, ErrNotFound)

	f.now = f.now.Add(49 * time.Hour)
	_, err = f.ConfirmEmail(f.ctx, second)
	f.is(err, ErrNotFound)
	f.ok(f.ResendConfirmation(f.ctx, id, link(&third)))

	r, err := f.Confirmation(f.ctx, third) // a scanner opens the link
	f.ok(err)
	if !r.ConfirmedAt.IsZero() {
		t.Error("only looking at the link confirms the address")
	}
	for range 2 { // pressing twice is fine
		r, err = f.ConfirmEmail(f.ctx, third)
		f.ok(err)
	}
	if r.ID != id || r.ConfirmedAt.IsZero() {
		t.Errorf("confirmed %+v", r)
	}
	f.is(f.ResendConfirmation(f.ctx, id, plain), ErrState)

	// Nobody can use the form to flood an address.
	id, _ = f.draft("bob@private.example", false)
	sent := 1
	for range 20 {
		f.now = f.now.Add(2 * time.Minute)
		if err := f.ResendConfirmation(f.ctx, id, plain); err == nil {
			sent++
		} else if !errors.Is(err, ErrState) { // the form is still open
			f.is(err, ErrTooMany)
		}
		if err := f.StartOver(f.ctx, id); err != nil {
			t.Fatal(err)
		}
		f.ok(f.SaveDetails(f.ctx, id, details("bob@private.example")))
		if err := f.Submit(f.ctx, id, plain); err == nil {
			sent++
		} else {
			f.is(err, ErrTooMany)
		}
	}
	if sent != 5 {
		t.Errorf("%d confirmation emails in 40 minutes, want 5", sent)
	}
}

func TestOnePersonOneRun(t *testing.T) {
	f := open(t)
	f.queued("alice@private.example", false)
	_, secret := f.draft("Alice@Private.example", false)
	_, err := f.ConfirmEmail(f.ctx, secret)
	f.is(err, ErrEmailBusy)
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
	f.ok(f.Sign(f.ctx, dry, "Carol", "I authorize.", false))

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
	if tokens, _ := f.Tokens(f.ctx); len(tokens) != 1 {
		t.Errorf("tokens left: %+v", tokens)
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
