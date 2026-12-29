// Package results turns what Delistd recorded into the groups of the summary.
package results

import (
	"net/url"
	"slices"
	"time"

	"github.com/ricolehn/expunge/internal/delistd"
	"github.com/ricolehn/expunge/internal/store"
)

// Group is a line of the summary. Every contacted broker is in exactly one.
type Group string

// The groups.
const (
	Deleted      Group = "deleted"
	NoData       Group = "no_data"
	Rejected     Group = "rejected"
	NoResponse   Group = "no_response"
	Skipped      Group = "skipped"
	Open         Group = "open"
	NotDelivered Group = "not_delivered"
)

// Groups lists them in the order of the summary.
var Groups = []Group{Deleted, NoData, Rejected, NoResponse, Skipped, Open, NotDelivered}

// Title is the name of the group as people see it.
func (g Group) Title() string {
	switch g {
	case Deleted:
		return "Deleted"
	case NoData:
		return "No data about you"
	case Rejected:
		return "Rejected"
	case NoResponse:
		return "No response"
	case Skipped:
		return "Skipped, needed a manual step"
	case Open:
		return "Still open or unclear"
	case NotDelivered:
		return "Not delivered"
	}
	return ""
}

// Meaning explains the group in one sentence.
func (g Group) Meaning() string {
	switch g {
	case Deleted:
		return "The company says it deleted your data. Expunge can't check this."
	case NoData:
		return "The company says it has nothing about you."
	case Rejected:
		return "The company refused."
	case NoResponse:
		return "No answer has arrived."
	case Skipped:
		return "The company wants something Expunge can't do, such as a web form, a phone code or an ID. You can do these yourself if you want."
	case Open:
		return "The company has answered without a clear result, or it isn't certain that the email arrived."
	case NotDelivered:
		return "The email could not be delivered."
	}
	return ""
}

// Final reports whether waiting longer can't change the group.
func (g Group) Final() bool { return g != Open && g != NoResponse }

// Verdict is the group of one broker, and for skipped ones the page where the
// person can go on alone.
type Verdict struct {
	Group Group
	URL   string
}

// Judge decides the group of a contacted broker.
//
// Delistd's own overall status is not used: its value "confirmed" also means
// that a confirmation link was accepted, which doesn't prove a deletion. A
// reply only counts as a result if Delistd is sure of it. Everything it wants
// a person to look at is unclear.
func Judge(q store.Request, b delistd.BrokerReport) Verdict {
	if q.State == store.RequestFailed {
		return Verdict{Group: NotDelivered}
	}

	var result, form, confirm, other, bounce *delistd.Response
	replies := slices.Clone(b.Responses)
	slices.SortStableFunc(replies, func(a, b delistd.Response) int { return a.ReceivedAt.Compare(b.ReceivedAt) })
	for i := range replies {
		r := &replies[i]
		switch r.Type {
		case delistd.TypeSuccess, delistd.TypeNoData, delistd.TypeRejected:
			switch {
			case r.NeedsReview:
				other = r
			// "We have nothing about you" after "we deleted it" is the same
			// good news, not a correction.
			case r.Type == delistd.TypeNoData && result != nil && result.Type == delistd.TypeSuccess:
			default:
				result = r
			}
		case delistd.TypeForm:
			form = r
		case delistd.TypeConfirmation:
			confirm = r
		case delistd.TypeBounced:
			bounce = r
		default: // pending, unknown, and whatever a later version adds
			other = r
		}
	}

	// The link may come from an answer, which anybody can write, so it has to be
	// the address of a website and nothing else.
	manual := func(link string) Verdict {
		for _, l := range []string{link, q.OptOutURL, q.Website} {
			if u, err := url.Parse(l); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
				return Verdict{Group: Skipped, URL: l}
			}
		}
		return Verdict{Group: Skipped}
	}
	switch {
	case result != nil && result.Type == delistd.TypeSuccess:
		return Verdict{Group: Deleted}
	case result != nil && result.Type == delistd.TypeNoData:
		return Verdict{Group: NoData}
	case result != nil:
		return Verdict{Group: Rejected}
	case form != nil:
		return manual(form.FormURL)
	// Asked to confirm without a link: they want a code, a call or an ID.
	case confirm != nil && confirm.ConfirmURL == "":
		return manual("")
	case confirm != nil && q.LinkURL == confirm.ConfirmURL && q.LinkState == store.LinkFailed:
		return manual(confirm.ConfirmURL)
	case confirm != nil, other != nil:
		return Verdict{Group: Open}
	case bounce != nil:
		return Verdict{Group: NotDelivered}
	case q.State == store.RequestUnconfirmed:
		return Verdict{Group: Open}
	}
	return Verdict{Group: NoResponse}
}

// Link returns the newest confirmation link of a broker, or "".
func Link(b delistd.BrokerReport) string {
	var url string
	var at time.Time
	for _, r := range b.Responses {
		if r.Type == delistd.TypeConfirmation && r.ConfirmURL != "" && !r.ReceivedAt.Before(at) {
			url, at = r.ConfirmURL, r.ReceivedAt
		}
	}
	return url
}

// Of is the current group of a broker that was contacted.
func Of(q store.Request) Group {
	if g := Group(q.Result); slices.Contains(Groups, g) {
		return g
	}
	return Judge(q, delistd.BrokerReport{}).Group // no reply has been looked at yet
}

// Item is one broker in the summary.
type Item struct {
	Name, Website, URL string
	US                 bool
}

// Section is the summary of one set of brokers.
type Section struct {
	Counts map[Group]int
	Items  map[Group][]Item
	Total  int
}

func (s *Section) add(g Group, i Item) {
	if s.Counts == nil {
		s.Counts, s.Items = map[Group]int{}, map[Group][]Item{}
	}
	s.Counts[g]++
	s.Items[g] = append(s.Items[g], i)
	s.Total++
}

// All lists every broker of the section.
func (s *Section) All() []Item {
	var out []Item
	for _, g := range Groups {
		out = append(out, s.Items[g]...)
	}
	return out
}

// Summary has the numbers of a run: everything together, and European and
// worldwide companies apart from US ones.
type Summary struct {
	All, Europe, US Section
	// Planned are brokers that haven't been contacted yet.
	Planned int
	// Settled means that waiting longer can't change anything.
	Settled bool
}

// Summarize counts the brokers of a run. Only contacted ones are in a group.
func Summarize(requests []store.Request) *Summary {
	s := &Summary{Settled: true}
	for _, q := range requests {
		if q.State == store.RequestPlanned || q.State == store.RequestSending {
			s.Planned++
			s.Settled = false
			continue
		}
		g := Of(q)
		i := Item{Name: q.Name, Website: q.Website, URL: q.ResultURL, US: q.US}
		s.All.add(g, i)
		if q.US {
			s.US.add(g, i)
		} else {
			s.Europe.add(g, i)
		}
		s.Settled = s.Settled && g.Final()
	}
	return s
}

// Totals is the part of the summary that is kept without the person.
func (s *Summary) Totals() store.Totals {
	c := s.All.Counts
	return store.Totals{
		Runs: 1, Contacted: s.All.Total, Deleted: c[Deleted], NoData: c[NoData], Rejected: c[Rejected],
		NoResponse: c[NoResponse], Skipped: c[Skipped], Open: c[Open], NotDelivered: c[NotDelivered],
	}
}
