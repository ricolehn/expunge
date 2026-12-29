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

// Writer composes the emails, and the texts that pages and emails share.
type Writer struct {
	Config *config.Config
	Quota  config.Quota
	Now    time.Time

	badge   string // a remark above the email
	example bool   // every link leads to a page that says so
}

// NewWriter returns one that knows how far the warm-up of the daily limit is.
func NewWriter(first time.Time, c *config.Config, now time.Time) Writer {
	return Writer{Config: c, Quota: c.Quota(first), Now: now}
}

// Why explains the long wait to somebody for whom that many companies are
// contacted. It is shown before a run starts, on the status page and in the
// "started" email.
func (w Writer) Why(companies int) (title, text string) {
	wait, sending := int(w.Config.ReplyWait.Hours()/24), w.Quota.Days(companies, w.Now)
	weeks := max(1, int(math.Round(float64(wait+max(4, sending))/7)))
	title = fmt.Sprintf("Why does this take about %d weeks?", weeks)
	text = fmt.Sprintf("Sending your requests takes %s. After that, companies legally have one month to answer, and some reply late. "+
		"We wait %d days so your summary shows real results instead of a long list of open requests. You don't need to do anything in the meantime. "+
		"You'll get an email when your summary is ready.", w.takes(companies), wait)
	return title, text
}

// takes says how long it takes to write to that many companies.
func (w Writer) takes(companies int) string {
	if days := w.Quota.Days(companies, w.Now); days > 5 { // while the daily limit is still low
		return fmt.Sprintf("up to %d days", days)
	}
	return "two to five days"
}

// Expected estimates the day of the summary for a run with left companies
// still to contact.
func (w Writer) Expected(r *store.Run, left int) time.Time {
	if !r.SentAt.IsZero() {
		return r.SentAt.Add(w.Config.ReplyWait)
	}
	return w.Sent(left).Add(w.Config.ReplyWait)
}

// Sent estimates when the last of these requests goes out.
func (w Writer) Sent(left int) time.Time {
	return w.Now.Add(time.Duration(w.Quota.Days(left, w.Now)) * 24 * time.Hour)
}

// ReportedNote goes wherever the word "deleted" is shown as a result.
const ReportedNote = "“Deleted” is what the company told us. Expunge can't check whether it's true."

// TestNote goes wherever a test run shows results.
const TestNote = "This is a test run. No company was contacted, and the answers are made up to show you what a real result looks like."

// Date is how days are written everywhere, in the time zone of the server (TZ).
func Date(t time.Time) string { return t.Local().Format("2 January 2006") }

// Moment is a day with the time.
func Moment(t time.Time) string { return t.Local().Format("2 January 2006, 15:04 MST") }

func (w Writer) doc(preview string) *doc { return &doc{badge: w.badge, preview: preview} }

func (w Writer) url(path string) string {
	if w.example {
		path = "example"
	}
	return w.Config.URL(path)
}

func (w Writer) footer() string {
	return "Sent by Expunge at " + w.Config.BaseURL.Host + ". Answers go to the person who runs it: " + w.Config.AdminEmail
}

// status is the way to the status page. The personal link logs people in on
// any device. If the admin has replaced it, only the admin gives out the new
// one, because whoever had the old one may have entered this address.
func (w Writer) status(d *doc, r *store.Run) {
	if r.Link == "" || r.Replaced {
		d.button("See your status", w.url(""))
		return
	}
	d.button("See your status", w.url("t/"+r.Link))
	d.small("This is your personal link. It always works, on every device. Keep it to yourself: whoever has it can see your status.")
}

// Confirm asks for a click on a link. The address may be mistyped, so this
// email doesn't say anything about the person.
func (w Writer) Confirm(_ *store.Run, secret string) store.Message {
	d := w.doc("One tap, and everything else happens by itself.")
	d.title("Was that you?")
	d.p("Hello,")
	d.p("Somebody has signed on Expunge and entered this address. Expunge is a website that asks companies to delete personal data. If that was you, please confirm it. Then everything starts by itself.")
	d.button("Confirm and start", w.url("confirm/"+secret))
	d.small("The link works for 48 hours. Nothing is sent to any company before you have confirmed your address.")
	d.small("If it wasn't you, you can ignore this email. Nothing will happen.")
	return d.message("Please confirm your email address", w.footer())
}

// Queued tells the person their place in the queue.
func (w Writer) Queued(r *store.Run, position int) store.Message {
	d := w.doc("It starts by itself when it's your turn.")
	d.title("You are in the queue")
	d.p("Hello %s,", r.Details.FirstName)
	d.p("Thank you, everything is signed and confirmed. Expunge sends requests for %s at a time, so you are in a queue.", People(w.Config.MaxActive))
	d.hero(strconv.Itoa(position), "", "is your place in the queue")
	d.p("You are number %d in the queue. It starts by itself when it's your turn, and you'll get an email then. You don't need to do anything.", position)
	w.status(d, r)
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
func (w Writer) Started(r *store.Run, total, us int) store.Message {
	expected := Date(w.Expected(r, total))
	d := w.doc("Your summary will probably come around " + expected + ". You don't need to do anything.")
	d.title("Expunge has started")
	d.p("Hello %s,", r.Details.FirstName)
	if r.DryRun {
		d.p("This is a test run. Expunge shows what it would do, but doesn't contact any company.")
	} else {
		d.p("Expunge is now asking %s to delete your data.", companies(total))
	}
	d.steps([][2]string{
		{"Now: your requests go out", "This takes " + w.takes(total) + "."},
		{"Then: the companies answer", "They have one month. Expunge reads the answers and opens confirmation links for you."},
		{"Around " + expected + ": your summary", "You get an email that says who deleted your data."},
	})
	w.status(d, r)
	title, text := w.Why(total)
	d.box(title, text)
	d.h("Your choice about US companies")
	if us > 0 {
		d.p("US companies: yes. %d of them are in the US.", us)
	} else {
		d.p("US companies: no. Only European and worldwide companies are contacted.")
	}
	d.h("If a company writes to you directly")
	d.p("Some companies may answer to your own address instead of ours. Expunge can't see those emails. You can answer them yourself, but you don't have to. Never send anyone a copy of your ID or a password because of this.")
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
	gone := s.All.Count(results.Gone)
	subject := "Your Expunge run is complete"
	d := w.doc(fmt.Sprintf("%d of %s say your data is gone.", gone, companies(s.All.Total)))
	d.title("Is my data gone?")
	d.p("Hello %s,", r.Details.FirstName)
	if r.DryRun {
		subject = "Your Expunge test run is complete"
		d.p("Your test run is complete. No company was contacted. With real emails, Expunge would have written to %s. The answers below are made up to show you what your real result will look like.", companies(s.All.Total))
	} else {
		d.p("Your Expunge run is complete. It started on %s and ended on %s.", Date(r.StartedAt), Date(r.FinishedAt))
	}
	d.hero(strconv.Itoa(gone), "of "+companies(s.All.Total), "say your data is gone")
	d.answers(s.All)
	if n := s.All.Counts[results.Skipped]; n > 0 {
		d.p("%s something from you before they delete your data. The links are below, if you want to do that yourself.", map[bool]string{true: "One company wants", false: companies(n) + " want"}[n == 1])
	}
	w.status(d, r)
	d.h("All numbers")
	d.table(Rows(s.All))
	d.small("%s Many companies never answer, so a high number of “No response” is normal.", ReportedNote)
	if s.US.Total > 0 {
		d.h("European and worldwide companies")
		d.table(Rows(s.Europe))
		d.h("US companies")
		d.table(Rows(s.US))
	}
	d.lists(s, func(d *doc, region string, sec results.Section) {
		for _, a := range results.Answers {
			for _, g := range a.Groups() {
				if sec.Counts[g] == 0 {
					continue
				}
				d.h(fmt.Sprintf("%s%s (%d)", region, g.Title(), sec.Counts[g]))
				d.small("%s", g.Meaning())
				if g == results.Skipped {
					d.links(sec.Items[g])
				} else {
					d.names(sec.Items[g])
				}
			}
		}
	})
	d.h("What happens to your data")
	d.p("Your details, the emails and this list will be removed from Expunge on %s. If you want to keep the results, keep this email. You can also delete everything right away on your status page.", removed)
	return d.message(subject, w.footer())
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
	d := w.doc(paragraphs[0])
	d.title(capital(subject))
	for _, p := range paragraphs {
		d.p("%s", p)
	}
	d.button("Open the dashboard", w.url("admin"))
	return d.message("Expunge: "+subject, "Sent by Expunge at "+w.Config.BaseURL.Host+" to its admin")
}

func capital(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}
