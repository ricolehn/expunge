package delistd

// These tests run the real Delistd program against a fake Gmail account. They
// pin down what Expunge relies on, so that an update of Delistd that behaves
// differently fails here and not with somebody's requests.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/letter"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/testmail"
)

const (
	tag     = "k7m2q9tz"
	replyTo = "ourexpunge+" + tag + "@gmail.test"
	folder  = "Expunge/" + tag
)

var signedAt = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

type fixture struct {
	*testing.T
	mail  *testmail.Gmail
	run   *Run
	setup Setup
}

const testBrokers = `
brokers:
  - {id: acme, name: Acme Data GmbH, email: privacy@acme.example, website: "https://www.acme.example", region: eu, category: marketing, language: de}
  - {id: bravo, name: Bravo Ltd, email: dpo@bravo.example, website: "https://bravo.example", region: global, category: marketing}
  - {id: credit, name: Credit Agency, email: datenschutz@credit.example, website: "https://credit.example", region: eu, category: financial-b2b}
  - {id: us-corp, name: US Corp, email: privacy@uscorp.example, website: "https://uscorp.example", region: us, category: marketing, email_countries: [DE]}
  - {id: french, name: French Only, email: rgpd@french.example, website: "https://french.example", region: eu, category: marketing, countries: [FR]}
`

func start(t *testing.T) *fixture {
	t.Helper()
	bin := testmail.Delistd(t)
	mail := testmail.New(t)
	home := t.TempDir()
	list := filepath.Join(home, "list.yaml")
	if err := os.WriteFile(list, []byte(testBrokers), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := brokers.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	prog := &Program{Path: bin, Home: home, MachineID: filepath.Join(home, "machine-id")}
	f := &fixture{T: t, mail: mail, run: prog.Open(filepath.Join(home, "run"))}
	f.setup = Setup{
		Person: Person{
			FirstName: "Zoë", LastName: "Müller-Łukasz", NameVariants: []string{"Zoe Mueller"},
			Emails: []string{"zoe@private.example", "old@private.example"},
			Phone:  "+49 30 123456", Address: "Hauptstraße 1", City: "Köln", PostalCode: "50667", Country: "DE",
			PreviousAddresses: []string{"Altweg 2, 10115 Berlin"}, DateOfBirth: "1990-04-23",
		},
		Mailbox: Mailbox{
			Login: mail.Address, Password: mail.Password,
			SMTPHost: mail.Host, SMTPPort: mail.SMTPPort, IMAPHost: mail.Host, IMAPPort: mail.IMAPPort,
			AuthServerID: "mx.google.com",
		},
		ReplyTo: replyTo, Folder: folder, DailyLimit: 200, Brokers: l.All(),
		Letter: letter.Letter{Country: "DE", Tag: tag, SignedAt: signedAt}.Template(),
	}
	f.write()
	return f
}

func (f *fixture) write() {
	f.Helper()
	if err := f.run.Write(f.setup); err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		if de, ok := err.(*Error); ok {
			f.Fatalf("%v\n%s", err, de.Output)
		}
		f.Fatal(err)
	}
}

func (f *fixture) report(broker string) BrokerReport {
	f.Helper()
	r, err := f.run.Export(f.Context())
	f.must(err)
	return r.Broker(broker)
}

func (f *fixture) send(broker string) testmail.Email {
	f.Helper()
	f.must(f.run.Send(f.Context(), broker, false))
	mails := f.mail.Emails()
	if len(mails) == 0 {
		f.Fatal("nothing was sent")
	}
	return mails[len(mails)-1]
}

func TestSendOneLetter(t *testing.T) {
	f := start(t)
	m := f.send("acme")
	t.Logf("From: %s <%s>\nTo: %s\nSubject: %s\nMessage-ID: %s\n\n%s", m.FromName, m.From, m.To, m.Subject, m.MessageID, m.Text)
	if m.From != replyTo || m.FromName != "Expunge" || m.To != "privacy@acme.example" {
		t.Errorf("from %q <%s> to %s", m.FromName, m.From, m.To)
	}
	if want := "Erasure request for Zoë Müller-Łukasz [XP-K7M2Q9TZ]"; m.Subject != want {
		t.Errorf("subject %q, want %q", m.Subject, want)
	}
	for _, want := range []string{
		"Acme Data GmbH", "on behalf of Zoë Müller-Łukasz", letter.Authorization, "29 December 2026",
		"Article 17", "Article 21", "Confirm the deletion in writing",
		"- Also known as: Zoe Mueller", "- Email: zoe@private.example, old@private.example", "- Phone: +49 30 123456",
		"- Street address: Hauptstraße 1", "- City: Köln", "- Postal code: 50667", "- Country: Germany",
		"- Previous addresses: Altweg 2, 10115 Berlin", "- Date of birth: 1990-04-23",
		"Please answer to " + replyTo,
	} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("the letter lacks %q", want)
		}
	}
	if strings.Contains(m.Text, "%") || strings.Contains(m.Text, "{{") {
		t.Error("the letter has a placeholder left")
	}
	b := f.report("acme")
	if r := b.Last(); r == nil || r.Status != StatusSent || r.MessageID != m.MessageID || r.Failed() {
		t.Errorf("record %+v, want sent with Message-ID %s", r, m.MessageID)
	}
}

// Delistd writes its record after the email. If it dies in between, an email
// that went out leaves no trace, so "no record" must never be read as "not
// sent". Here the server has taken the letter and Delistd is killed before the
// answer arrives.
func TestKilledWhileSending(t *testing.T) {
	f := start(t)
	taken, killed := make(chan struct{}), make(chan struct{})
	f.mail.AfterData(func(testmail.Email) error {
		close(taken)
		<-killed
		return nil
	})
	cmd := exec.Command(f.run.prog.Path, "send", "--profile", profileID, "--status", "never", "--broker", "acme",
		"--config", f.run.config(), "--brokers", f.run.brokers())
	cmd.Dir, cmd.Env = f.run.dir, f.run.prog.env()
	f.must(cmd.Start())
	<-taken
	f.must(cmd.Process.Kill())
	_ = cmd.Wait()
	close(killed)
	f.mail.AfterData(nil)

	for range 100 {
		if len(f.mail.Emails()) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(f.mail.Emails()); n != 1 {
		t.Fatalf("the server has %d emails, want 1", n)
	}
	if r := f.report("acme").Last(); r != nil {
		t.Logf("Delistd now leaves a record: %+v", r)
	}
	f.send("bravo") // nothing is locked or broken afterwards
}

func TestNeverSendsTwice(t *testing.T) {
	f := start(t)
	f.send("acme")
	f.must(f.run.Send(t.Context(), "acme", false))
	f.must(f.run.Send(t.Context(), "acme", true))
	if n := len(f.mail.Emails()); n != 1 {
		t.Fatalf("%d emails, want 1", n)
	}
}

// Delistd skips categories, regions and countries by default. Expunge decides
// that itself, so a broker in the run's list must always get its email.
func TestEveryBrokerInTheListIsSent(t *testing.T) {
	f := start(t)
	for _, id := range []string{"acme", "bravo", "credit", "us-corp", "french"} {
		f.send(id)
	}
	if n := len(f.mail.Emails()); n != 5 {
		t.Fatalf("%d emails, want 5", n)
	}
}

func TestBrokerOutsideTheListIsRefused(t *testing.T) {
	f := start(t)
	if err := f.run.Send(t.Context(), "spokeo", false); err == nil {
		t.Error("a broker that is not in the run's list was accepted")
	}
	if n := len(f.mail.Emails()); n != 0 {
		t.Errorf("%d emails, want none", n)
	}
}

func TestRefusedRecipient(t *testing.T) {
	f := start(t)
	f.mail.Refuse(func(_, to string) error {
		if to == "privacy@acme.example" {
			return testmail.ErrNoUser
		}
		return nil
	})
	f.must(f.run.Send(t.Context(), "acme", false))
	r := f.report("acme").Last()
	if r == nil || !r.Failed() {
		t.Fatalf("record %+v, want failed", r)
	}
	if !r.RecipientRefused() || r.LimitReached() {
		t.Errorf("not recognised as a refused recipient: %q", r.Error)
	}
	f.mail.Refuse(nil)
	f.must(f.run.Send(t.Context(), "acme", false))
	if n := len(f.mail.Emails()); n != 0 {
		t.Errorf("a failed broker was sent without asking for a retry")
	}
	f.must(f.run.Send(t.Context(), "acme", true))
	if n := len(f.mail.Emails()); n != 1 {
		t.Errorf("retry sent %d emails, want 1", n)
	}
	// Every attempt gets a record of its own. Counting them is how a restart
	// tells an old failure from the outcome of the attempt it interrupted.
	if b := f.report("acme"); b.Last().Failed() || len(b.Requests) != 2 {
		t.Errorf("records after the retry: %+v", b.Requests)
	}
}

func TestErrorTexts(t *testing.T) {
	f := start(t)
	check := func(broker, what string, limit bool) {
		t.Helper()
		err := f.run.Send(t.Context(), broker, false)
		r := f.report(broker).Last()
		if r == nil {
			t.Fatalf("%s: no record (command error: %v)", what, err)
		}
		if !r.Failed() || r.LimitReached() != limit || r.RecipientRefused() {
			t.Errorf("%s: status %q, text %q (limit: %v, recipient: %v)", what, r.Status, r.Error, r.LimitReached(), r.RecipientRefused())
		}
	}
	f.mail.RefuseLogin(true)
	check("acme", "login refused", false)
	f.mail.RefuseLogin(false)
	f.mail.Refuse(func(string, string) error { return testmail.ErrLimit })
	check("bravo", "limit at RCPT", true)
	f.mail.Refuse(nil)
	f.mail.AfterData(func(testmail.Email) error { return testmail.ErrLimit })
	check("credit", "limit after DATA", true)
	f.mail.AfterData(nil)
	f.mail.Stop()
	check("us-corp", "server gone", false)
}

// The website shows people the letter before they sign. It has to be the one
// that Delistd sends, for every country and with all fields or only the
// required ones.
func TestShownLetterIsTheRealOne(t *testing.T) {
	f := start(t)
	check := func(d person.Details) {
		t.Helper()
		l := letter.Letter{Country: d.Country, Tag: tag, SignedAt: signedAt}
		f.must(f.run.Remove())
		f.setup.Letter = l.Template()
		f.setup.Person = Person{FirstName: d.FirstName, LastName: d.LastName, NameVariants: d.PreviousNames, Emails: d.Emails(), Phone: d.Phone,
			Address: d.Street, City: d.City, State: d.State, PostalCode: d.PostalCode, Country: d.Country, PreviousAddresses: d.PreviousAddresses, DateOfBirth: d.BirthDate}
		f.write()
		got := f.send("acme")
		subject, body, err := l.Show(d, replyTo, "Acme Data GmbH")
		f.must(err)
		if strings.TrimSpace(got.Text) != strings.TrimSpace(body) || got.Subject != subject {
			t.Errorf("%s: shown\n%s\n%s\nbut sent\n%s\n%s", d.Country, subject, body, got.Subject, got.Text)
		}
	}
	for _, c := range person.Countries {
		check(person.Details{FirstName: "Zoë", LastName: "Müller", Email: "zoe@private.example", Country: c.Code})
	}
	check(person.Details{FirstName: "Zoë", LastName: "O'Brien & Söhne", Email: "zoe@private.example", OtherEmails: []string{"a@b.example", "c@d.example"}, Country: "GB",
		PreviousNames: []string{"Zoe One", "Zoe <Two>"}, Phone: "+44 20 123456", Street: "1 High Street", City: "Leeds", State: "West Yorkshire", PostalCode: "LS1",
		PreviousAddresses: []string{"2 Old Road, York", "3 Low Road, Hull"}, BirthDate: "1990-04-23"})
}

// If the connection breaks after the letter went out, nobody can know whether
// it arrived. It must count as sent.
func TestNoAnswerCountsAsSent(t *testing.T) {
	f := start(t)
	f.mail.HangUp(func(testmail.Email) bool { return true })
	f.must(f.run.Send(t.Context(), "acme", false))
	r := f.report("acme").Last()
	if r == nil || r.Failed() {
		t.Fatalf("record %+v, want one that is not failed", r)
	}
	t.Logf("status %q, text %q", r.Status, r.Error)
	f.mail.HangUp(nil)
	f.must(f.run.Send(t.Context(), "acme", false))
	f.must(f.run.Send(t.Context(), "acme", true))
	if n := len(f.mail.Emails()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
}

func TestPreviewSendsNothing(t *testing.T) {
	f := start(t)
	f.must(f.run.Preview(t.Context(), []string{"acme", "bravo", "credit"}))
	if n := len(f.mail.Emails()); n != 0 {
		t.Errorf("%d emails, want none", n)
	}
	if r := f.report("acme").Last(); r != nil {
		t.Errorf("a preview left a record: %+v", r)
	}
	f.send("acme") // and it is not in the way of the real one
}

func TestStoredPassword(t *testing.T) {
	f := start(t)
	f.send("acme")
	err := filepath.WalkDir(f.run.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if strings.Contains(string(b), f.mail.Password) {
			t.Errorf("%s has the password in plain text", d.Name())
		}
		info, _ := d.Info()
		t.Logf("%s %v %d bytes", d.Name(), info.Mode(), len(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.send("bravo") // still able to read its own encrypted password
	f.setup.Mailbox.Password = "changed"
	f.write()
	if err := f.run.Send(t.Context(), "credit", false); err != nil {
		t.Log(err)
	}
	if r := f.report("credit").Last(); r == nil || !r.Failed() {
		t.Errorf("a changed password was not picked up: %+v", r)
	}
}
