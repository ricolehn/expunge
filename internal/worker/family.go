package worker

import (
	"cmp"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ricolehn/expunge/internal/delistd"
	"github.com/ricolehn/expunge/internal/store"
)

// Some companies share a domain, and a few even a mailbox. Delistd only looks
// at the domain: it files an answer from there under the last company in its
// list that has it, no matter who was asked. If that one hasn't been asked
// yet, the answer is even missing in Delistd's export. So
//
//   - the letter to each of them has a reference of its own, like XP-ABCD2345-2,
//   - Delistd's list has only the one that was asked first while it reads the
//     mailbox, so that no answer gets lost,
//   - and then every answer goes to the company whose reference or address it
//     has.

// family is a group of companies that answer from the same domain. The order
// never changes during a run, because the references depend on it.
type family []store.Request

// families finds the groups among the companies of a run. Everybody else has a
// domain of their own.
func families(requests []store.Request) []family {
	leader := make([]int, len(requests))
	find := func(i int) int {
		for leader[i] != i {
			i = leader[i]
		}
		return i
	}
	who := map[string]int{} // address or domain to one of the companies that have it
	for i, q := range requests {
		leader[i] = i
		for _, s := range q.Senders {
			if j, known := who[s]; known {
				leader[find(i)] = find(j)
			} else {
				who[s] = i
			}
		}
	}
	for s, i := range who { // an answer from a subdomain counts for the domain as well
		if strings.Contains(s, "@") {
			continue
		}
		for _, domain, more := strings.Cut(s, "."); more; _, domain, more = strings.Cut(domain, ".") {
			if j, known := who[domain]; known {
				leader[find(i)] = find(j)
			}
		}
	}
	groups := map[int]family{}
	for i, q := range requests {
		groups[find(i)] = append(groups[find(i)], q)
	}
	var out []family
	for _, f := range groups {
		if len(f) > 1 {
			slices.SortFunc(f, func(a, b store.Request) int { return cmp.Compare(a.BrokerID, b.BrokerID) })
			out = append(out, f)
		}
	}
	return out
}

// marks returns the last part of the references, by the name of the company.
func marks(requests []store.Request) map[string]int {
	out := map[string]int{}
	for _, f := range families(requests) {
		for i, q := range f {
			out[q.Name] = i + 1
		}
	}
	return out
}

// asked are the companies that may answer, in the order they were asked. Those
// without a record in Delistd come last, because its export leaves them out.
func (f family) asked() []store.Request {
	var known, unknown []store.Request
	for _, q := range f {
		switch {
		case q.State != store.RequestSent && q.State != store.RequestUnconfirmed:
		case q.MessageID != "":
			known = append(known, q)
		default:
			unknown = append(unknown, q)
		}
	}
	slices.SortStableFunc(known, func(a, b store.Request) int { return a.FinishedAt.Compare(b.FinishedAt) })
	return append(known, unknown...)
}

// hidden are the companies that Delistd must not know while it reads: all but
// the first one that was asked.
func hidden(requests []store.Request) map[string]bool {
	out := map[string]bool{}
	for _, f := range families(requests) {
		if asked := f.asked(); len(asked) > 0 {
			for _, q := range f {
				if q.BrokerID != asked[0].BrokerID {
					out[q.BrokerID] = true
				}
			}
		}
	}
	return out
}

// answers returns what each company of a run has answered. together are the
// ones that share a domain with another company that was asked.
func answers(rep *delistd.Report, requests []store.Request, tag string) (of map[string]delistd.BrokerReport, together map[string]bool) {
	of, together = map[string]delistd.BrokerReport{}, map[string]bool{}
	for _, q := range requests {
		of[q.BrokerID] = rep.Broker(q.BrokerID)
	}
	for _, f := range families(requests) {
		asked := f.asked()
		if len(asked) == 0 {
			continue
		}
		sorted := map[string][]delistd.Response{}
		for _, q := range f {
			for _, a := range of[q.BrokerID].Responses {
				from := f.from(a, tag, q.BrokerID, asked)
				sorted[from] = append(sorted[from], a)
			}
		}
		for _, q := range f {
			b := of[q.BrokerID]
			b.Responses = sorted[q.BrokerID]
			of[q.BrokerID] = b
			together[q.BrokerID] = len(asked) > 1
		}
	}
	return of, together
}

var ownReference = regexp.MustCompile(`(?i)\bXP-([a-z0-9]{8})-(\d{1,2})\b`)

// from finds out which of the companies that were asked has sent an answer.
// filed is where Delistd has put it.
func (f family) from(a delistd.Response, tag, filed string, asked []store.Request) string {
	was := func(id string) bool {
		return slices.ContainsFunc(asked, func(q store.Request) bool { return q.BrokerID == id })
	}
	for _, text := range []string{a.Subject, a.Body} {
		found := map[string]bool{}
		for _, m := range ownReference.FindAllStringSubmatch(text, -1) {
			if n, _ := strconv.Atoi(m[2]); strings.EqualFold(m[1], tag) && n >= 1 && n <= len(f) && was(f[n-1].BrokerID) {
				found[f[n-1].BrokerID] = true
			}
		}
		if len(found) == 1 {
			for id := range found {
				return id
			}
		}
	}
	addr := a.From
	if p, err := mail.ParseAddress(addr); err == nil {
		addr = p.Address
	}
	var same []string
	for _, q := range asked {
		if slices.Contains(q.Senders, strings.ToLower(addr)) {
			same = append(same, q.BrokerID)
		}
	}
	switch {
	case len(same) == 1:
		return same[0]
	case was(filed):
		return filed
	}
	return asked[0].BrokerID
}
