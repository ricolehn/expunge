package mail

import (
	"fmt"
	"time"

	"github.com/ricolehn/expunge/internal/letter"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

// Example is one kind of email with made-up data, so that the admin can see it
// before anybody gets a real one.
type Example struct {
	Name    string // what it is
	When    string // who gets it, and when
	Message store.Message
}

// Examples writes every kind of email once.
func (w Writer) Examples() []Example {
	const kinds = 6
	w.example = true
	started := w.Now.Add(-w.Config.ReplyWait - 3*24*time.Hour)
	r := &store.Run{Link: "EXAMPLE", Tag: "example", StartedAt: started, FinishedAt: w.Now,
		Details: person.Details{FirstName: "Alex", LastName: "Example", Email: "alex@example.com", Country: "DE", City: "Berlin"}}
	next := func(n int) Writer {
		x := w
		x.badge = fmt.Sprintf("Example %d of %d. The person and the numbers are made up.", n, kinds)
		return x
	}
	subject, body, err := letter.Letter{Country: r.Details.Country, Tag: r.Tag, SignedAt: started}.Show(r.Details, w.Config.Mail.PlusAddress(r.Tag), "Example Company")
	if err != nil {
		body = err.Error() // the tests make sure that this never happens
	}
	x := next(kinds)
	x.badge = fmt.Sprintf("Example %d of %d. Companies get this as plain text, without the design.", kinds, kinds)
	d := x.doc("What every company gets.")
	d.title("What every company gets")
	d.p("The subject is: %s", subject)
	d.letter(body)

	all := []Example{
		{"Confirm the address", "To the person, after signing. The run starts when they confirm.", next(1).Confirm(r, "EXAMPLE")},
		{"In the queue", "To the person, if others are being sent for.", next(2).Queued(r, 2)},
		{"Started", "To the person, when the first request goes out.", next(3).Started(r, 231, 0)},
		{"Summary", "To the person, at the end.", next(4).Summary(r, exampleResults(w.Config.URL("example")))},
		{"Notice to you", "To you, if something needs your attention.", next(5).Admin("this is what a notice looks like", "If something needs your attention, for example because Google refuses the login, you get an email like this one.", "You get at most one a day about the same thing.")},
		{"Request to a company", "To every company, in the person's name.", d.message("Request to a company", "Sent by Expunge at "+w.Config.BaseURL.Host)},
	}
	for i := range all {
		all[i].Message.Subject = fmt.Sprintf("Example %d of %d: %s", i+1, kinds, all[i].Message.Subject)
	}
	return all
}

// exampleResults are the numbers of the example in the project's plan.
func exampleResults(url string) *results.Summary {
	var all []store.Request
	for _, g := range []struct {
		group results.Group
		n     int
	}{{results.Deleted, 38}, {results.NoData, 36}, {results.Rejected, 8}, {results.NoResponse, 126}, {results.Skipped, 14}, {results.Open, 6}, {results.NotDelivered, 3}} {
		for range g.n {
			q := store.Request{Name: fmt.Sprintf("Example Company %d", len(all)+1), State: store.RequestSent, Result: string(g.group)}
			if g.group == results.Skipped {
				q.ResultURL = url
			}
			all = append(all, q)
		}
	}
	return results.Summarize(all)
}
