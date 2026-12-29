package worker

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
)

const (
	saysDeleted = "We have deleted your personal data from our systems. Your erasure request has been completed."
	saysNothing = "We have searched our systems and found no personal data about you."
	saysClick   = "Please confirm your request by clicking this link: https://www.shared.example/confirm/abc123"
)

// use replaces the companies of a test.
func (f *fixture) use(write func(path string) error) {
	f.Helper()
	f.ok(write(f.list))
	f.restart()
	f.brokers = map[string]brokers.Broker{} // some share an address, so collect can't tell them apart
}

// letters returns the emails to companies by the name they greet.
func (f *fixture) letters() map[string]testmail.Email {
	out := map[string]testmail.Email{}
	for _, e := range f.g.Emails() {
		if _, rest, ok := strings.Cut(e.Text, "Dear "); ok && strings.Contains(e.Subject, "[XP-") {
			name, _, _ := strings.Cut(rest, " privacy team")
			out[name] = e
		}
	}
	return out
}

// readNow reads the mailbox without waiting for the next hour.
func (f *fixture) readNow() {
	f.Helper()
	f.ok(f.w.Store.SetMeta(f.Context(), metaReadAt, "0"))
	_, err := f.w.replies(f.Context())
	f.ok(err)
}

func (f *fixture) requests(run string) map[string]store.Request {
	f.Helper()
	list, err := f.w.Store.Requests(f.Context(), run)
	f.ok(err)
	out := map[string]store.Request{}
	for _, q := range list {
		out[q.Name] = q
	}
	return out
}

// two is a run with two companies that share a domain. The first one to be
// asked is called first; the order is random.
func two(t *testing.T, mailA, mailB string) (f *fixture, run, first, second string) {
	f = setup(t, 1, 0, nil)
	const a, b = "Company A", `"B" & Söhne`
	f.use(func(path string) error {
		return os.WriteFile(path, fmt.Appendf(nil, `brokers:
  - {id: zz, name: Company A, email: %s, website: "https://www.shared.example", region: eu, category: marketing}
  - {id: aa, name: '"B" & Söhne', email: %s, website: "https://www.b.example", region: eu, category: marketing}
`, mailA, mailB), 0o600)
	})
	run = f.person("Alice", false)
	f.until("the first letter is out", 2*time.Hour, func() bool { return len(f.letters()) == 1 })
	if _, ok := f.letters()[a]; ok {
		return f, run, a, b
	}
	return f, run, b, a
}

// Whoever answers from a shared domain, from whatever address: the answer
// counts for the right company, and only for that one.
func TestSharedDomain(t *testing.T) {
	const legal, privacy = "legal@shared.example", "privacy@shared.example"
	for _, tt := range []struct {
		name  string
		b     string         // address of company B; A has legal@
		from  string         // where both answers come from, if not from their own addresses
		reply testmail.Reply // what the answers look like
	}{
		{"own addresses", privacy, "", testmail.Reply{}},
		{"own addresses and nothing else to go by", privacy, "", testmail.Reply{Subject: "Your request", NoThread: true}},
		{"one mailbox", legal, "", testmail.Reply{}},
		{"one mailbox and only a quote", legal, "", testmail.Reply{Subject: "Your request", NoThread: true, Quote: true}},
		{"a ticket system", privacy, "noreply@shared.example", testmail.Reply{NoThread: true}},
		{"a ticket system elsewhere", privacy, "help@ticket.example", testmail.Reply{}},
	} {
		for _, early := range []bool{false, true} { // the first answers before the second is asked
			t.Run(fmt.Sprintf("%s, early: %v", tt.name, early), func(t *testing.T) {
				f, run, first, second := two(t, legal, tt.b)
				answer := func(name, text string) {
					f.Helper()
					e, r := f.letters()[name], tt.reply
					ref := "XP-" + strings.ToUpper(f.run(run).Tag) + "-"
					if !strings.Contains(e.Subject, "["+ref) || !strings.Contains(e.Text, "keep the reference "+ref) {
						t.Fatalf("no reference of its own: %s\n%s", e.Subject, e.Text)
					}
					r.Body, r.From = text, tt.from
					if r.From == "" {
						r.From = "Privacy Team <" + e.To + ">"
					}
					f.g.Reply(e, r)
				}
				if early {
					answer(first, saysNothing)
					f.readNow()
					if got := f.requests(run)[first]; got.Result != string(results.NoData) {
						t.Errorf("the first answer is missing: %+v", got)
					}
				}
				f.until("the second letter is out", 5*time.Hour, func() bool { return len(f.letters()) == 2 })
				if !early {
					answer(first, saysNothing)
				}
				f.pass(2 * time.Hour)
				got := f.requests(run)
				if got[first].Result != string(results.NoData) || results.Of(got[second]) != results.NoResponse {
					t.Errorf("one answer: %s, %s", results.Of(got[first]), results.Of(got[second]))
				}
				answer(second, saysDeleted)
				f.pass(2 * time.Hour)
				got = f.requests(run)
				if got[first].Result != string(results.NoData) || got[second].Result != string(results.Deleted) {
					t.Errorf("two answers: %s, %s", got[first].Result, got[second].Result)
				}
			})
		}
	}

	// Nobody can say whose answer this is. It counts, but only once.
	t.Run("no trace", func(t *testing.T) {
		f, run, _, _ := two(t, legal, privacy)
		f.until("the second letter is out", 5*time.Hour, func() bool { return len(f.letters()) == 2 })
		for _, e := range f.letters() {
			f.g.Reply(e, testmail.Reply{From: "noreply@shared.example", Subject: "Your request", Body: saysDeleted, NoThread: true})
			break
		}
		f.pass(2 * time.Hour)
		n := map[results.Group]int{}
		for _, q := range f.requests(run) {
			n[results.Of(q)]++
		}
		if n[results.Deleted] != 1 || n[results.NoResponse] != 1 {
			t.Errorf("results: %v", n)
		}
	})

	// Delistd opens the newest link of a company, and that may be the link of
	// the other one. So the person gets it.
	t.Run("a link", func(t *testing.T) {
		f, run, first, second := two(t, legal, privacy)
		f.until("the second letter is out", 5*time.Hour, func() bool { return len(f.letters()) == 2 })
		f.g.Reply(f.letters()[second], testmail.Reply{From: f.letters()[second].To, Body: saysClick})
		f.pass(2 * time.Hour)
		got := f.requests(run)
		if q := got[second]; q.Result != string(results.Skipped) || q.ResultURL != "https://www.shared.example/confirm/abc123" || results.Of(got[first]) != results.NoResponse {
			t.Errorf("%+v\n%+v", got[first], q)
		}
	})
}

// shared are the companies of the real list that share a domain.
func shared(t *testing.T, country string) (all []brokers.Broker, groups int) {
	t.Helper()
	list, err := brokers.Load("full")
	if err != nil {
		t.Fatal(err)
	}
	chosen := list.Select(brokers.Choice{Country: country, Regions: []string{"eu"}, US: true, ExcludedCategories: []string{"financial-b2b", "requires-id"}})
	var requests []store.Request
	for _, b := range chosen {
		requests = append(requests, store.Request{BrokerID: b.ID, Name: b.Name, Senders: b.Senders()})
	}
	names, domains := map[string]string{}, map[string]string{}
	for _, f := range families(requests) {
		groups++
		for _, q := range f {
			b, _ := list.Broker(q.BrokerID)
			all = append(all, b)
			if other := names[q.Name]; other != "" {
				t.Errorf("%s and %s have the same name, so their letters have the same reference", other, q.BrokerID)
			}
			names[q.Name] = q.BrokerID
		}
	}
	for _, q := range requests {
		if names[q.Name] == q.BrokerID {
			continue
		}
		for _, s := range q.Senders {
			if other := domains[s]; other != "" {
				t.Errorf("%s and %s share %s, and nobody has noticed", other, q.BrokerID, s)
			}
			domains[s] = q.BrokerID
		}
	}
	return all, groups
}

func TestFamilies(t *testing.T) {
	for _, country := range []string{"AT", "CH", "DE", "ES", "FR", "GB", "IT", "NL", "PL", "SE"} {
		all, groups := shared(t, country)
		if groups < 10 || len(all) < 2*groups || len(all) > 80 {
			t.Errorf("%s: %d companies in %d groups", country, len(all), groups)
		}
		for _, id := range []string{"acxiom", "acxiom-germany", "stirista", "lighthouse-list"} {
			if country == "DE" && !slices.ContainsFunc(all, func(b brokers.Broker) bool { return b.ID == id }) {
				t.Errorf("%s has a domain of its own", id)
			}
		}
	}

	// A subdomain belongs to its domain, and the order of the list doesn't matter.
	list := []store.Request{
		{BrokerID: "d", Senders: []string{"x@other.example", "other.example"}},
		{BrokerID: "c", Senders: []string{"x@risk.shared.example", "risk.shared.example"}},
		{BrokerID: "b", Senders: []string{"x@b.example", "b.example", "shared.example"}},
		{BrokerID: "a", Senders: []string{"y@b.example", "b.example"}},
		{BrokerID: "e", Senders: []string{"e@gmail.com", "e.example"}},
		{BrokerID: "f", Senders: []string{"f@gmail.com", "f.example"}},
	}
	for range 5 {
		got := families(list)
		if len(got) != 1 || len(got[0]) != 3 || got[0][0].BrokerID != "a" || got[0][1].BrokerID != "b" || got[0][2].BrokerID != "c" {
			t.Errorf("groups: %+v", got)
		}
		list = append(list[1:], list[0])
	}
}

// Every real company that shares a domain answers, and no answer gets lost.
func TestRealFamilies(t *testing.T) {
	f := setup(t, 1, 0, nil)
	all, _ := shared(t, "DE")
	f.use(func(path string) error { return brokers.WriteFile(path, all) })
	id := f.person("Alice", true)
	f.until("everybody is asked", 3*day, func() bool { return f.state(id) == store.StateWaiting })
	for _, e := range f.letters() {
		f.g.Reply(e, testmail.Reply{From: e.To, Body: saysDeleted})
	}
	f.pass(2 * time.Hour)
	for name, q := range f.requests(id) {
		if q.Result != string(results.Deleted) {
			t.Errorf("the answer of %s is lost: %s", name, results.Of(q))
		}
	}
}
