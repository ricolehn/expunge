package mail

import (
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

// Why explains the long wait to somebody for whom that many companies are
// contacted. It is shown before a run starts, on the status page and in the
// "started" email.
func Why(c *config.Config, companies int) (title, text string) {
	wait, sending := int(c.ReplyWait.Hours()/24), SendingDays(c, companies)
	weeks := max(1, int(math.Round(float64(wait+max(4, sending))/7)))
	takes := "two to five days"
	if sending > 5 { // while the daily limit is still low
		takes = fmt.Sprintf("up to %d days", sending)
	}
	title = fmt.Sprintf("Why does this take about %d weeks?", weeks)
	text = fmt.Sprintf("Sending your requests takes %s. After that, companies legally have one month to answer, and some reply late. "+
		"We wait %d days so your summary shows real results instead of a long list of open requests. You don't need to do anything in the meantime. "+
		"You'll get an email when your summary is ready.", takes, wait)
	return title, text
}

// ReportedNote goes wherever the word "deleted" is shown as a result.
const ReportedNote = "“Deleted” is what the company told us. Expunge can't check whether it's true."

// Writer composes the emails.
type Writer struct{ Config *config.Config }

// Date is how days are written everywhere.
func Date(t time.Time) string { return t.Format("2 January 2006") }

func (w Writer) footer() string {
	return "Sent by Expunge at " + w.Config.BaseURL.Host + ". Answers go to the person who runs it: " + w.Config.AdminEmail
}

// SendingDays estimates how long sending to n companies takes.
func SendingDays(c *config.Config, n int) int {
	perDay := min(c.DailyPerUser, max(1, c.DailyTotal/c.MaxActive))
	return max(1, int(math.Ceil(float64(n)/float64(perDay))))
}

// Expected estimates the day of the summary for a run with left companies
// still to contact.
func Expected(c *config.Config, r *store.Run, left int, now time.Time) time.Time {
	if !r.SentAt.IsZero() {
		return r.SentAt.Add(c.ReplyWait)
	}
	return now.Add(time.Duration(SendingDays(c, left)) * 24 * time.Hour).Add(c.ReplyWait)
}

// Confirm asks for a click on a link. The address may be mistyped, so this
// email doesn't say anything about the person.
func (w Writer) Confirm(_ *store.Run, secret string) store.Message {
	var d doc
	d.p("Hello,")
	d.p("this address was entered on Expunge, a website that asks companies to delete personal data. If that was you, please confirm that the address is yours.")
	d.button("Confirm my email address", w.Config.URL("confirm/"+secret))
	d.p("The link works for 48 hours. Nothing is sent to any company before you have confirmed your address and signed the authorization.")
	d.p("If it wasn't you, you can ignore this email. Nothing will happen.")
	return d.message("Please confirm your email address", w.footer())
}

// Queued tells the person their place in the queue.
func (w Writer) Queued(r *store.Run, position int) store.Message {
	var d doc
	d.p("Hello %s,", r.Details.FirstName)
	d.p("thank you, your authorization is signed. Expunge sends requests for %s at a time, so you are in a queue.", People(w.Config.MaxActive))
	d.p("You are number %d in the queue.", position)
	d.p("It starts by itself when it's your turn, and you'll get an email then. You don't need to do anything.")
	d.button("See your status", w.Config.URL(""))
	return d.message("You are in the queue", w.footer())
}

// People writes a small number of people in words.
func People(n int) string {
	switch n {
	case 1:
		return "one person"
	case 2:
		return "two people"
	}
	return strconv.Itoa(n) + " people"
}

func companies(n int) string {
	if n == 1 {
		return "1 company"
	}
	return strconv.Itoa(n) + " companies"
}

// Started says that sending has begun. total includes the us companies.
func (w Writer) Started(r *store.Run, total, us int, now time.Time) store.Message {
	var d doc
	d.p("Hello %s,", r.Details.FirstName)
	if r.DryRun {
		d.p("this is a test run. Expunge shows what it would do, but doesn't contact any company.")
	} else {
		d.p("Expunge is now asking %s to delete your data.", companies(total))
	}
	if us > 0 {
		d.p("Your choice about US companies: yes. %s of them are in the US.", strconv.Itoa(us))
	} else {
		d.p("Your choice about US companies: no. Only European and worldwide companies are contacted.")
	}
	title, text := Why(w.Config, total)
	d.h(title)
	d.p("%s", text)
	d.p("Your summary will probably come around %s.", Date(Expected(w.Config, r, total, now)))
	d.h("If a company writes to you directly")
	d.p("Some companies may answer to your own address instead of ours. Expunge can't see those emails. You can answer them yourself, but you don't have to. Never send anyone a copy of your ID or a password because of this.")
	d.button("See your status", w.Config.URL(""))
	return d.message("Expunge has started", w.footer())
}

// Rows are the numbers of a section in the order of the summary.
func Rows(s results.Section) [][2]string {
	rows := [][2]string{{"Brokers contacted", strconv.Itoa(s.Total)}}
	for _, g := range results.Groups {
		rows = append(rows, [2]string{g.Title(), strconv.Itoa(s.Counts[g])})
	}
	return rows
}

// Summary reports the final results.
func (w Writer) Summary(r *store.Run, s *results.Summary) store.Message {
	removed := Date(r.FinishedAt.Add(w.Config.DeleteAfter))
	var d doc
	d.p("Hello %s,", r.Details.FirstName)
	if r.DryRun {
		d.p("your test run is complete. No company was contacted. With real emails, Expunge would have written to %s:", companies(s.All.Total))
		d.lists(s, func(d *doc, _ string, sec results.Section) { d.names(sec.All()) })
		d.p("Your details will be removed from Expunge on %s, or as soon as you choose “Delete everything”.", removed)
		d.button("Open Expunge", w.Config.URL(""))
		return d.message("Your Expunge test run is complete", w.footer())
	}

	d.p("your Expunge run is complete. It started on %s and ended on %s.", Date(r.StartedAt), Date(r.FinishedAt))
	d.table(Rows(s.All))
	d.p("%s Many companies never answer, so a high number of “No response” is normal.", ReportedNote)
	if s.US.Total > 0 {
		d.h("European and worldwide companies")
		d.table(Rows(s.Europe))
		d.h("US companies")
		d.table(Rows(s.US))
	}
	d.lists(s, func(d *doc, region string, sec results.Section) {
		for _, g := range results.Groups {
			if sec.Counts[g] == 0 {
				continue
			}
			d.h(fmt.Sprintf("%s%s (%d)", region, g.Title(), sec.Counts[g]))
			d.p("%s", g.Meaning())
			if g == results.Skipped {
				d.links(sec.Items[g])
			} else {
				d.names(sec.Items[g])
			}
		}
	})
	d.h("What happens to your data")
	d.p("Your details, the emails and this list will be removed from Expunge on %s. If you want to keep the results, keep this email. You can also delete everything right away on the website.", removed)
	d.button("Open Expunge", w.Config.URL(""))
	return d.message("Your Expunge run is complete", w.footer())
}

// lists calls f for each set of companies that has any.
func (d *doc) lists(s *results.Summary, f func(d *doc, region string, sec results.Section)) {
	if s.US.Total == 0 {
		f(d, "", s.Europe)
		return
	}
	f(d, "Europe and worldwide: ", s.Europe)
	f(d, "US: ", s.US)
}

// Admin writes to the person who runs the site. It must not say anything about
// the people who use it.
func (w Writer) Admin(subject string, paragraphs ...string) store.Message {
	var d doc
	for _, p := range paragraphs {
		d.p("%s", p)
	}
	return d.message("Expunge: "+subject, "Sent by Expunge at "+w.Config.BaseURL.Host+" to its admin")
}
