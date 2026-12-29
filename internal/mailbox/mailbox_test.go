package mailbox

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

const (
	alice = "k7m2q9tz"
	bob   = "w4r8xhbn"
	carol = "ddcc4455" // deleted
)

type positions map[string]store.Folder

func (p positions) Folder(_ context.Context, name string) (store.Folder, error) { return p[name], nil }
func (p positions) SetFolder(_ context.Context, name string, f store.Folder) error {
	p[name] = f
	return nil
}

type fixture struct {
	*testing.T
	g   *testmail.Gmail
	a   *Account
	pos positions
	dir *store.Directory
}

func start(t *testing.T) *fixture {
	g := testmail.New(t)
	return &fixture{T: t, g: g, pos: positions{},
		a: &Account{Host: g.Host, Port: g.IMAPPort, Login: g.Address, Password: g.Password, TLS: &tls.Config{RootCAs: g.RootCAs}},
		dir: &store.Directory{
			Tags:       map[string]string{alice: "run-alice", bob: "run-bob", carol: ""},
			MessageIDs: map[string]string{"acme.alice@gmail.test": "run-alice", "acme.bob@gmail.test": "run-bob", "solo.alice@gmail.test": "run-alice"},
			Senders:    map[string]string{"privacy@acme.example": "", "acme.example": "", "solo.example": "run-alice", "owner@gmail.com": "run-bob"},
		}}
}

func (f *fixture) sort() []string {
	f.Helper()
	var filed []string
	if err := f.a.Sort(f.Context(), f.pos, f.dir, func(run string) error { filed = append(filed, run); return nil }); err != nil {
		f.Fatal(err)
	}
	slices.Sort(filed)
	return slices.Compact(filed)
}

// letter is what a broker got from us. If Gmail replaces the sender address,
// the tag is only left in the subject and the text.
func letter(broker, tag, name string, rewritten bool) testmail.Email {
	from := "ourexpunge+" + tag + "@gmail.test"
	if rewritten {
		from = "ourexpunge@gmail.test"
	}
	who := map[string]string{alice: "alice", bob: "bob", carol: "carol"}[tag]
	return testmail.Email{From: from, To: "privacy@" + broker + ".example", Subject: "Erasure request for " + name + " [XP-" + strings.ToUpper(tag) + "]",
		MessageID: "<" + broker + "." + who + "@gmail.test>", Text: "I write on behalf of " + name + ".\n\nPlease answer to ourexpunge+" + tag + "@gmail.test.\n"}
}

func where(g *testmail.Gmail, text string) string {
	for _, folder := range append([]string{testmail.Inbox, testmail.Spam, testmail.Trash}, g.Folders()...) {
		for _, raw := range g.Raw(folder) {
			if strings.Contains(string(raw), text) {
				return folder
			}
		}
	}
	return "nowhere"
}

func TestSort(t *testing.T) {
	const privacy = "Acme Privacy <privacy@acme.example>"
	for _, rewritten := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewritten=%v", rewritten), func(t *testing.T) {
			f := start(t)
			toAlice, toBob, toCarol := letter("acme", alice, "Alice Test", rewritten), letter("acme", bob, "Bob Test", rewritten), letter("acme", carol, "Carol Test", rewritten)
			solo := letter("solo", alice, "Alice Test", rewritten)
			box := "Expunge/"
			want := map[string]string{}
			n := 0
			add := func(want_ string, deliver func(mark string)) {
				n++
				mark := fmt.Sprintf("mark-%02d", n)
				deliver(mark)
				want[mark] = want_
			}
			reply := func(orig testmail.Email, r testmail.Reply) func(string) {
				return func(mark string) { r.Body = mark; f.g.Reply(orig, r) }
			}

			add(box+alice, reply(toAlice, testmail.Reply{From: privacy}))
			add(box+bob, reply(toBob, testmail.Reply{From: privacy}))
			add(box+bob, reply(toBob, testmail.Reply{From: privacy, Folder: testmail.Spam}))
			// a ticket system without thread, but with the old subject
			add(box+alice, reply(toAlice, testmail.Reply{From: "no-reply@helpdesk.example", NoThread: true, Subject: "[Ticket 4711] " + toAlice.Subject}))
			// neither thread nor subject, only the quoted letter
			add(box+bob, reply(toBob, testmail.Reply{From: privacy, NoThread: true, Subject: "Your request", Quote: true}))
			add(box+alice, func(mark string) {
				f.g.Bounce(testmail.Email{MessageID: toAlice.MessageID, To: mark, Raw: []byte("From: x\r\n\r\n")})
			})
			// a mail server that only names the letter's Message-ID
			add(box+alice, func(mark string) {
				f.g.Reply(toAlice, testmail.Reply{From: "postmaster@relay.example", To: f.g.Address, NoThread: true, Subject: "Undeliverable", Body: mark + "\nOriginal-Message-ID: " + toAlice.MessageID})
			})
			// the text is encoded
			add(box+alice, func(mark string) {
				body := base64.StdEncoding.EncodeToString([]byte(mark + " Your request XP-" + strings.ToUpper(alice) + " is done."))
				f.g.Deliver(testmail.Inbox, []byte("From: "+privacy+"\r\nTo: ourexpunge@gmail.test\r\nX-Mark: "+mark+"\r\nSubject: Done\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n"+body+"\r\n"))
			})
			// no trace of whom it's about: only one person wrote to this company
			add(box+alice, reply(solo, testmail.Reply{From: "team@mail.solo.example", To: f.g.Address, NoThread: true, Subject: "Your request"}))
			add(box+bob, reply(solo, testmail.Reply{From: "owner@gmail.com", To: f.g.Address, NoThread: true, Subject: "Your request"}))
			// no trace, and two people wrote to this one
			add(box+unassigned, reply(toAlice, testmail.Reply{From: privacy, To: f.g.Address, NoThread: true, Subject: "Your request"}))
			// The stronger evidence counts: a help desk may list every open
			// case of "our" account in each answer.
			both := "Your open cases: XP-" + alice + ", XP-" + bob
			add(box+bob, func(mark string) {
				f.g.Reply(toBob, testmail.Reply{From: privacy, To: f.g.Address, Subject: "Your request", Body: mark + both})
			})
			add(box+alice, func(mark string) {
				f.g.Reply(toAlice, testmail.Reply{From: privacy, To: f.g.Address, NoThread: true, Body: mark + both})
			})
			// names two people, also if only one of them wrote to that company
			add(box+unassigned, reply(solo, testmail.Reply{From: "team@solo.example", To: f.g.Address, NoThread: true, Subject: "XP-" + alice + " and XP-" + bob}))
			add(box+unassigned, reply(toAlice, testmail.Reply{From: privacy, To: f.g.Address, NoThread: true, Subject: "XP-" + alice + " and XP-" + bob}))
			// nothing to do with us
			add(testmail.Inbox, reply(toAlice, testmail.Reply{From: "no-reply@accounts.google.test", To: f.g.Address, NoThread: true, Subject: "Security alert"}))
			add(testmail.Inbox, reply(toAlice, testmail.Reply{From: "somebody@gmail.com", To: f.g.Address, NoThread: true, Subject: "Hello XP-USERS +12345678@"}))
			add(testmail.Spam, reply(toAlice, testmail.Reply{From: "win@lottery.example", To: f.g.Address, NoThread: true, Subject: "You won", Folder: testmail.Spam}))
			// a late answer about somebody whose data is deleted
			add("nowhere", reply(toCarol, testmail.Reply{From: privacy, NoThread: true}))

			if got := f.sort(); !slices.Equal(got, []string{"run-alice", "run-bob"}) {
				t.Errorf("filed for %v", got)
			}
			for mark, folder := range want {
				if got := where(f.g, mark); got != folder {
					t.Errorf("%s is in %s, want %s", mark, got, folder)
				}
			}
			for _, raw := range f.g.Everything() {
				if strings.Contains(strings.ToLower(string(raw)), carol) {
					t.Errorf("mail about the deleted person is still stored:\n%s", raw)
				}
			}

			// The next round only looks at new mail.
			if got := f.sort(); len(got) != 0 {
				t.Errorf("filed again for %v", got)
			}
			f.g.Reply(toAlice, testmail.Reply{From: privacy, Body: "mark-new"})
			if got := f.sort(); !slices.Equal(got, []string{"run-alice"}) || where(f.g, "mark-new") != box+alice {
				t.Errorf("new mail filed for %v, in %s", got, where(f.g, "mark-new"))
			}
		})
	}
}

// Nothing is lost if the server renumbers the folder.
func TestSortAfterRenumbering(t *testing.T) {
	f := start(t)
	f.pos["INBOX"] = store.Folder{Validity: 99, LastUID: 500}
	f.g.Reply(letter("acme", alice, "Alice Test", false), testmail.Reply{From: "privacy@acme.example", Body: "mark"})
	if got := f.sort(); !slices.Equal(got, []string{"run-alice"}) {
		t.Errorf("filed for %v", got)
	}
}

func TestSortMany(t *testing.T) {
	f := start(t)
	for i := range 170 {
		f.g.Reply(letter("acme", []string{alice, bob}[i%2], "X", false), testmail.Reply{From: "privacy@acme.example", Body: "mark"})
	}
	f.sort()
	if a, b, left := f.g.Count("Expunge/"+alice), f.g.Count("Expunge/"+bob), f.g.Count(testmail.Inbox); a != 85 || b != 85 || left != 0 {
		t.Errorf("%d and %d filed, %d left", a, b, left)
	}
}

func TestPurge(t *testing.T) {
	for _, rewritten := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewritten=%v", rewritten), func(t *testing.T) {
			f := start(t)
			raw := func(head, body string) []byte {
				return []byte(head + "\r\nDate: Mon, 11 Jan 2027 09:00:00 +0000\r\n\r\n" + body + "\r\n")
			}
			both := func(tag, name, email string) {
				l := letter("acme", tag, name, rewritten)
				f.g.Deliver(testmail.Sent, raw("From: "+l.From+"\r\nTo: "+l.To+"\r\nSubject: "+l.Subject+"\r\nMessage-ID: "+l.MessageID, l.Text+email))
				// Expunge's own emails, two of them to a mistyped address
				f.g.Deliver(testmail.Sent, raw("From: ourexpunge@gmail.test\r\nTo: typo@private.example\r\nSubject: Please confirm\r\nMessage-ID: <"+tag+".5.1799@expunge.example.com>", "Hello"))
				f.g.Deliver(testmail.Sent, raw("From: ourexpunge@gmail.test\r\nTo: typo@private.example\r\nSubject: Please confirm\r\nX-Expunge-Ref: "+tag+"\r\nMessage-ID: <replaced"+tag+"@mail.gmail.com>", "Hello"))
				f.g.Deliver(testmail.Sent, raw("From: ourexpunge@gmail.test\r\nTo: "+email+"\r\nSubject: You are in the queue\r\nMessage-ID: <"+tag+".7.1799@expunge.example.com>", "Hello "+name))
				f.g.Reply(l, testmail.Reply{From: "privacy@acme.example", Body: "Dear " + name})
				f.g.Reply(l, testmail.Reply{From: "privacy@acme.example", Body: "Dear " + name, Folder: testmail.Spam})
				f.g.Reply(l, testmail.Reply{From: "privacy@acme.example", Body: "Dear " + name, To: f.g.Address, NoThread: true, Subject: "Your request"}) // ends up unassigned
				f.g.Reply(l, testmail.Reply{From: "someone@else.example", Body: "About " + name, To: f.g.Address, NoThread: true, Subject: "Hello"})       // stays in the inbox
				f.g.Bounce(testmail.Email{MessageID: "<" + tag + ".7.1799@expunge.example.com>", To: email, Raw: raw("To: "+email, "")})                   // of a confirmation email
				f.g.Deliver(testmail.Trash, raw("From: x@acme.example\r\nTo: "+l.From+"\r\nSubject: Re: "+l.Subject, "Dear "+name))
			}
			both(alice, "Alice Test", "alice@private.example")
			both(bob, "Bob Test", "bob@private.example")
			f.sort()
			f.g.Deliver(testmail.Inbox, raw("From: x@y.example\r\nTo: "+f.g.Address+"\r\nSubject: Malice Testing and malice@private.example", "not about her"))
			before := len(f.g.Everything())

			p := store.Purge{Tag: alice, Name: "Alice Test", Emails: []string{"alice@private.example"}, Since: time.Now()}
			for range 2 { // doing it again, for example after a crash, is fine
				if err := f.a.Purge(t.Context(), p, []string{"<acme.alice@gmail.test>"}); err != nil {
					t.Fatal(err)
				}
			}
			bobs := 0
			for _, m := range f.g.Everything() {
				s := strings.ToLower(string(m))
				if strings.Contains(s, alice) || strings.Contains(s, "alice test") && !strings.Contains(s, "malice") || strings.Contains(s, "<acme.alice") || strings.Contains(s, " alice@private") {
					t.Errorf("still stored:\n%s", m)
				}
				if strings.Contains(s, "bob") || strings.Contains(s, bob) {
					bobs++
				}
			}
			if bobs != 10 || len(f.g.Everything()) != 11 || before != 21 {
				t.Errorf("%d of %d messages left, %d about Bob, want 11 of 21 and 10", len(f.g.Everything()), before, bobs)
			}
			if slices.Contains(f.g.Folders(), "Expunge/"+alice) || !slices.Contains(f.g.Folders(), "Expunge/"+bob) {
				t.Errorf("folders: %v", f.g.Folders())
			}
		})
	}
}

func TestClean(t *testing.T) {
	f := start(t)
	l := letter("acme", alice, "Alice Test", false)
	f.g.SetClock(func() time.Time { return time.Now().Add(-80 * 24 * time.Hour) })
	f.g.Reply(l, testmail.Reply{From: "privacy@acme.example", To: f.g.Address, NoThread: true, Subject: "Your request", Body: "old"})
	f.g.SetClock(time.Now)
	f.g.Reply(l, testmail.Reply{From: "privacy@acme.example", To: f.g.Address, NoThread: true, Subject: "Your request", Body: "recent"})
	f.sort()
	if err := f.a.Clean(t.Context(), time.Now().Add(-75*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if all := f.g.Everything(); len(all) != 1 || !strings.Contains(string(all[0]), "recent") {
		t.Errorf("%d messages left", len(all))
	}
}

func TestFolderAndErrors(t *testing.T) {
	f := start(t)
	for range 2 {
		if name, err := f.a.Folder(t.Context(), alice); err != nil || name != "Expunge/"+alice {
			t.Errorf("folder %q, %v", name, err)
		}
	}
	if i, err := f.a.Check(t.Context()); err != nil || i != (Info{Trash: testmail.Trash, Spam: testmail.Spam, All: testmail.AllMail}) {
		t.Errorf("check: %+v, %v", i, err)
	}
	f.g.RefuseLogin(true)
	if _, err := f.a.Check(t.Context()); !errors.Is(err, ErrLogin) {
		t.Errorf("wrong password: %v", err)
	}
	f.g.Stop()
	if _, err := f.a.Check(t.Context()); err == nil || errors.Is(err, ErrLogin) {
		t.Errorf("server gone: %v", err)
	}
}
