package worker

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

// These are the seven points that have to hold before the first real run, each
// with the real Delistd program sending to a fake Gmail account.

// 1. No broker email can go out without a confirmed address and a signed
// authorization.
func TestNothingWithoutConfirmationAndSignature(t *testing.T) {
	f := setup(t, 6, 0, nil)
	ctx, s := t.Context(), f.w.Store
	f.draft("Alice") // never confirms
	id, secret := f.draft("Bob")
	f.pass(12 * time.Hour)
	if _, err := s.ConfirmEmail(ctx, secret); err != nil { // never signs
		t.Fatal(err)
	}
	f.pass(3 * day)
	if len(f.sent) != 0 {
		t.Fatalf("%d emails to brokers", len(f.sent))
	}
	if len(f.userMail("Alice")) != 1 || len(f.userMail("Bob")) != 1 {
		t.Error("the confirmation emails didn't go out, so the test proves nothing")
	}

	f.ok(s.Sign(ctx, id, "Bob Test-Surname", "I authorize.", false))
	f.until("sent", day, func() bool { return f.state(id) == store.StateWaiting })
	if len(f.sent) != 6 {
		t.Errorf("%d emails after the signature, want 6", len(f.sent))
	}
}

// 2. A person never gets more than 200 broker emails in any 24 hours. The
// numbers are smaller here; a test in the store package uses the real ones.
func TestDailyLimits(t *testing.T) {
	for name, c := range map[string]struct{ perPerson, total, mostPerPerson, mostTotal int }{
		"of a person":    {10, 40, 10, 20},
		"of the account": {10, 14, 7, 14},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 24, 0, func(conf *config.Config) { conf.DailyPerUser, conf.DailyTotal = c.perPerson, c.total })
			f.person("Alice", false)
			f.person("Bob", false)
			f.until("sent", 10*day, func() bool { return len(f.sent) == 48 })
			most, mostTotal := 0, 0
			for i, a := range f.sent {
				per := map[string]int{}
				total := 0
				for _, b := range f.sent[i:] {
					if b.at.Sub(a.at) < day {
						per[b.run]++
						total++
						most = max(most, per[b.run])
					}
				}
				mostTotal = max(mostTotal, total)
				if i > 0 && a.at.Sub(f.sent[i-1].at) < 30*time.Second {
					t.Errorf("only %v between two emails", a.at.Sub(f.sent[i-1].at))
				}
			}
			// Reaching the limits matters too, or it takes longer than it has to.
			if most != c.mostPerPerson || mostTotal != c.mostTotal {
				t.Errorf("busiest 24 hours: %d emails for one person and %d in total, want %d and %d", most, mostTotal, c.mostPerPerson, c.mostTotal)
			}
		})
	}
}

// 3. A third person is queued and starts by themselves when a slot is free.
func TestThirdPersonWaits(t *testing.T) {
	f := setup(t, 8, 0, nil)
	alice, bob, carol := f.person("Alice", false), f.person("Bob", false), f.person("Carol", false)
	f.step()
	if f.state(alice) != store.StateSending || f.state(bob) != store.StateSending || f.state(carol) != store.StateQueued {
		t.Fatalf("Alice %s, Bob %s, Carol %s", f.state(alice), f.state(bob), f.state(carol))
	}
	if _, told := f.userMail("Alice")["You are in the queue"]; told {
		t.Error("Alice started at once but was told about a queue")
	}
	if m, told := f.userMail("Carol")["You are in the queue"]; !told || !strings.Contains(m.Text, "You are number 1 in the queue.") {
		t.Errorf("Carol's queue email: %q", m.Text)
	}
	f.until("Carol's turn", 2*day, func() bool { return f.state(carol) == store.StateSending })
	if len(f.to(alice)) != 8 && len(f.to(bob)) != 8 {
		t.Error("Carol started before anyone was done")
	}
	if _, told := f.userMail("Carol")["Expunge has started"]; !told {
		t.Error("Carol doesn't know that it has started")
	}
	f.until("all sent", 2*day, func() bool { return f.state(carol) == store.StateWaiting })
	for _, id := range []string{alice, bob, carol} {
		if len(f.to(id)) != 8 {
			t.Errorf("%d of 8 companies contacted for %s", len(f.to(id)), id)
		}
	}
	f.noDuplicates()
	// While two people are being sent for, they take turns.
	for i := 1; i < 10; i++ {
		if f.sent[i].run == f.sent[i-1].run {
			t.Errorf("emails %d and %d are both for %s", i-1, i, f.sent[i].run)
		}
	}
}

// 5. US brokers are only contacted if the person ticked the box.
func TestUSOnlyByChoice(t *testing.T) {
	f := setup(t, 5, 5, nil)
	without, with := f.person("Alice", false), f.person("Bob", true)
	f.until("sent", 2*day, func() bool { return f.state(without) == store.StateWaiting && f.state(with) == store.StateWaiting })
	us := map[string]int{}
	for _, s := range f.sent {
		if s.us {
			us[s.run]++
		} else if us[s.run] > 0 {
			t.Error("a European company was contacted after a US one")
		}
	}
	if len(f.to(without)) != 5 || us[without] != 0 {
		t.Errorf("without the box: %d companies, %d of them in the US", len(f.to(without)), us[without])
	}
	if len(f.to(with)) != 10 || us[with] != 5 {
		t.Errorf("with the box: %d companies, %d of them in the US", len(f.to(with)), us[with])
	}
	if m := f.userMail("Alice")["Expunge has started"].Text; !strings.Contains(m, "US companies: no") || !strings.Contains(m, "asking 5 companies") {
		t.Errorf("Alice's email:\n%s", m)
	}
	if m := f.userMail("Bob")["Expunge has started"].Text; !strings.Contains(m, "US companies: yes. 5 of them") || !strings.Contains(m, "asking 10 companies") {
		t.Errorf("Bob's email:\n%s", m)
	}
}

// script lets the first companies answer in every way there is.
func (f *fixture) script() {
	reply := func(body string) func(testmail.Email) {
		return func(e testmail.Email) {
			f.g.Reply(e, testmail.Reply{From: "Privacy <" + e.To + ">", Body: body, Quote: true})
		}
	}
	for i, answer := range []func(testmail.Email){
		reply("Hello,\n\nwe have deleted all your personal data from our systems.\n\nRegards"),
		reply("Hello,\n\nwe do not hold any personal data about you.\n\nRegards"),
		reply("Hello,\n\nwe are unable to process your request, because we are required by law to keep this data.\n\nRegards"),
		reply("Hello,\n\nplease submit your request through our web form: https://www.eu03.example/privacy-request-form\n\nRegards"),
		reply("Hello,\n\nplease confirm your request by clicking this link: https://www.eu04.example/confirm?token=abc\n\nRegards"),
		reply("Hello,\n\nwe have received your request and will process it within 30 days.\n\nRegards"),
		f.g.Bounce,
		// Anyone could have written this in the company's name.
		func(e testmail.Email) {
			f.g.Reply(e, testmail.Reply{From: e.To, Body: "We have deleted all your personal data.", Unsigned: true, NoThread: true})
		},
	} {
		f.answers[fmt.Sprintf("privacy@eu%02d.example", i)] = answer
	}
}

// 6. The groups in the summary add up to the number contacted. A complete run
// with every kind of answer, up to the deletion after 30 days.
func TestCompleteRun(t *testing.T) {
	f := setup(t, 12, 2, nil)
	f.script()
	id := f.person("Alice", true)
	f.until("sent", 2*day, func() bool { return f.state(id) == store.StateWaiting })
	last := f.sent[len(f.sent)-1].at
	f.pass(5 * time.Hour)
	f.skip(44 * day)
	f.until("complete", 5*day, func() bool { return f.state(id) == store.StateComplete })
	if waited := f.clock.Sub(last); waited < 45*day || waited > 45*day+2*time.Hour {
		t.Errorf("the summary came %v after the last request, want 45 days", waited)
	}
	f.noDuplicates()

	m, ok := f.userMail("Alice")["Your Expunge run is complete"]
	if !ok {
		t.Fatal("no summary email")
	}
	want := map[string]int{"Brokers contacted": 14, "Deleted": 1, "No data about you": 1, "Rejected": 1, "No response": 6,
		"Skipped, needed a manual step": 2, "Still open or unclear": 2, "Not delivered": 1}
	sum := 0
	for title, n := range want {
		if !strings.Contains(m.Text, fmt.Sprintf("\n%s:%s%d\n", title, strings.Repeat(" ", 36-len(title)-1-len(fmt.Sprint(n))), n)) {
			t.Errorf("the email doesn't say %s: %d", title, n)
		}
		if title != "Brokers contacted" {
			sum += n
		}
	}
	if sum != want["Brokers contacted"] {
		t.Fatalf("the test itself doesn't add up: %d", sum)
	}
	for _, link := range []string{"- EU03 Data: https://www.eu03.example/privacy-request-form", "- EU04 Data: https://www.eu04.example/confirm?token=abc"} {
		if !strings.Contains(m.Text, link) {
			t.Errorf("%q is missing", link)
		}
	}
	if t.Failed() {
		t.Log(m.Text)
	}
	totals, err := f.w.Store.AllTotals(t.Context())
	f.ok(err)
	if totals != (store.Totals{Runs: 1, Contacted: 14, Deleted: 1, NoData: 1, Rejected: 1, NoResponse: 6, Skipped: 2, Open: 2, NotDelivered: 1}) {
		t.Errorf("totals %+v", totals)
	}

	// 30 days later everything about her is gone, except these numbers.
	tag := f.run(id).Tag
	f.skip(30*day - 3*time.Hour)
	if len(f.traces("alice")) == 0 {
		t.Error("deleted too early")
	}
	f.until("deleted", 5*time.Hour, func() bool { return f.state(id) == store.StateDeleted })
	if left := f.traces("alice", "Test-Surname", "Secret Street", "xp-"+tag, "+"+tag+"@"); len(left) > 0 {
		t.Errorf("still there: %v", left)
	}
	if totals, _ := f.w.Store.AllTotals(t.Context()); totals.Contacted != 14 {
		t.Errorf("the totals are gone: %+v", totals)
	}
}

// 7. "Delete everything" removes the profile, history and Gmail messages, at
// any moment, and stops the run.
func TestDeleteEverything(t *testing.T) {
	for _, when := range []string{"queued", "sending", "waiting", "complete"} {
		t.Run(when, func(t *testing.T) {
			f := setup(t, 9, 0, func(c *config.Config) { c.MaxActive = 1 })
			f.script()
			bob := ""
			if when == "queued" {
				bob = f.person("Bob", false)
				f.step()
			}
			alice := f.person("Alice", false)
			f.step()
			if when != "queued" {
				bob = f.person("Bob", false)
			}
			switch when {
			case "sending":
				f.until("half sent", day, func() bool { return len(f.to(alice)) == 4 })
				f.pass(61 * time.Minute) // answers are read
			case "waiting":
				f.until("sent", 2*day, func() bool { return f.state(alice) == store.StateWaiting })
				f.pass(2 * time.Hour)
			case "complete":
				f.until("sent", 2*day, func() bool { return f.state(alice) == store.StateWaiting })
				f.pass(2 * time.Hour)
				f.skip(45 * day)
				f.until("complete", day, func() bool { return f.state(alice) == store.StateComplete })
			}
			tag, before := f.run(alice).Tag, len(f.to(alice))
			texts := []string{"alice", "xp-" + tag, "+" + tag + "@", alice + "/"}
			if len(f.traces(texts...)) == 0 {
				t.Fatal("nothing to delete, so the test proves nothing")
			}

			f.ok(f.w.Store.Delete(t.Context(), alice))
			f.step()
			if f.state(alice) != store.StateDeleted {
				t.Fatalf("state %s", f.state(alice))
			}
			if left := f.traces(texts...); len(left) > 0 {
				t.Errorf("still there: %v", left)
			}
			// late answers go as well
			for _, s := range f.sent {
				if s.run == alice {
					f.g.Reply(s.email, testmail.Reply{From: s.email.To, Body: "Dear Alice, we have deleted your data.", Quote: true})
				}
			}
			f.pass(3 * time.Hour)
			if left := f.traces(texts...); len(left) > 0 {
				t.Errorf("late answers are kept: %v", left)
			}
			if n := len(f.to(alice)); n != before {
				t.Errorf("%d more emails after the deletion", n-before)
			}
			// Bob isn't affected.
			if when != "complete" { // then he is as far as Alice
				f.until("Bob waiting", 5*day, func() bool { return f.state(bob) == store.StateWaiting })
				f.pass(5 * time.Hour)
				f.skip(45 * day)
			}
			f.until("Bob complete", day, func() bool { return f.state(bob) == store.StateComplete })
			if m := f.userMail("Bob")["Your Expunge run is complete"].Text; !strings.Contains(m, "Brokers contacted:                 9\n") || !strings.Contains(m, "\nDeleted:                           1\n") {
				t.Errorf("Bob's summary:\n%s", m)
			}
		})
	}
}
