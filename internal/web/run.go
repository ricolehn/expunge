package web

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

const day = 24 * time.Hour

// ---- is my data gone? ----

// verdict answers the question in numbers.
type verdict struct {
	Whose       string // "your data" or "the data"
	Gone, Total int
	Final       bool
	Parts       []part
}

// part is one of the four answers, with the companies behind it.
type part struct {
	Answer         results.Answer
	Title, Meaning string
	Count          int
	From, Percent  float64 // where it is in the bar
	Groups         []group
}

// group is a line of the summary.
type group struct {
	Title, Meaning string
	Count          int
	Items          []results.Item
	Links          bool // the person can go on alone at these companies
}

func groups(s results.Section, of []results.Group, final bool) []group {
	var out []group
	for _, g := range of {
		l := group{Title: g.Title(), Meaning: g.Meaning(), Count: s.Counts[g], Items: s.Items[g], Links: g == results.Skipped}
		if !final && g == results.NoResponse {
			l.Title = "No response yet"
		}
		out = append(out, l)
	}
	return out
}

func judge(s results.Section, final bool) *verdict {
	v := &verdict{Whose: "your data", Gone: s.Count(results.Gone), Total: s.Total, Final: final}
	from := 0.0
	for _, a := range results.Answers {
		p := part{Answer: a, Title: a.Title(final), Meaning: a.Meaning(final), Count: s.Count(a), From: from, Groups: groups(s, a.Groups(), final)}
		if s.Total > 0 {
			p.Percent = 100 * float64(p.Count) / float64(s.Total)
		}
		from += p.Percent
		v.Parts = append(v.Parts, p)
	}
	return v
}

// forAdmin talks about the person instead of to them.
func (v *verdict) forAdmin() *verdict {
	v.Whose = "the data"
	for i, p := range v.Parts {
		v.Parts[i].Title = strings.NewReplacer("your data", "the data", "from you", "from the person").Replace(p.Title)
	}
	return v
}

// table has all numbers of one part of the companies. Everybody can check
// that they add up.
type table struct {
	Title string
	Total int
	Rows  []group
}

func tables(s *results.Summary, final bool) []table {
	if s.US.Total == 0 {
		return []table{{"", s.All.Total, groups(s.All, results.Groups, final)}}
	}
	return []table{
		{"European and worldwide companies", s.Europe.Total, groups(s.Europe, results.Groups, final)},
		{"US companies", s.US.Total, groups(s.US, results.Groups, final)},
	}
}

func (s *Server) summary(ctx context.Context, run *store.Run) (*results.Summary, error) {
	requests, err := s.Store.Requests(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if run.DryRun {
		requests = results.Pretend(requests, s.Config.URL("example"))
	}
	return results.Summarize(requests), nil
}

// ---- status ----

// meter is how far something is.
type meter struct {
	Label, Text string
	Done, Total int
	Percent     float64
}

func newMeter(label, text string, done, total int) *meter {
	done = max(0, min(done, total))
	m := &meter{Label: label, Text: text, Done: done, Total: total}
	if total > 0 {
		m.Percent = 100 * float64(done) / float64(total)
	}
	return m
}

// milestone is one line of the way from the signature to the deletion.
type milestone struct {
	Title, Text string
	Done, Now   bool
	Meter       *meter
}

type statusView struct {
	State     string
	Headline  string
	Text      string
	Position  int
	Verdict   *verdict
	Tables    []table
	Test      bool
	Real      bool // it can be started for real
	Paused    bool
	Way       []milestone
	US        bool
	CanChange bool
	WhyTitle  string
	WhyText   string
	Reported  string
	Removed   time.Time
	Link      string
	Mails     []store.Mail
}

func (s *Server) showStatus(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, s.place(run) == "/status") {
		return nil
	}
	ctx := r.Context()
	sum, err := s.summary(ctx, run)
	if err != nil {
		return err
	}
	write, err := s.writer(r)
	if err != nil {
		return err
	}
	final := run.State == store.StateComplete
	v := statusView{State: string(run.State), Headline: "Is my data gone?", US: run.US, CanChange: s.mayChooseUS(run), Reported: mail.ReportedNote, Link: s.personal(run)}
	left := sum.Planned
	switch run.State {
	case store.StateQueued:
		if v.Position, err = s.Store.QueuePosition(ctx, run.ID); err != nil {
			return err
		}
		v.Headline = "You are in the queue"
		if v.Position <= 1 {
			v.Headline = "You are next"
		}
		v.Text = "Expunge sends requests for " + mail.People(s.Config.MaxActive) + " at a time. It starts by itself when it's your turn, and you'll get an email then. You don't need to do anything."
		left = s.counts[run.Details.Country].with(run.US)
	case store.StateSending:
		v.Text = "Your requests are on their way. Come back whenever you like: this page is always up to date."
		if !run.DryRun {
			until, _, err := worker.Paused(ctx, s.Store)
			if err != nil {
				return err
			}
			v.Paused = !until.IsZero()
		}
	case store.StateWaiting:
		v.Text = "All requests are sent. Now the companies have to answer. Expunge reads the answers every hour."
	case store.StateComplete:
		v.Text = "Your run is complete. These are your final results."
	case store.StateCancelled:
		v.Headline = "Your run is cancelled"
		v.Text = "Nothing more is sent, and answers aren't read any more. " + sent(sum.All.Total, run.DryRun)
	}
	// A test doesn't touch what was started for real.
	v.Paused = v.Paused || run.State.Running() && s.Config.DryRun && !run.DryRun
	if run.Over() {
		v.Removed = run.FinishedAt.Add(s.Config.DeleteAfter)
	} else {
		v.WhyTitle, v.WhyText = write.Why(sum.All.Total + left)
	}
	if run.State != store.StateCancelled {
		v.Way = s.way(run, sum, write, left)
		if sum.All.Total > 0 {
			v.Verdict, v.Tables = judge(sum.All, final), tables(sum, final)
		}
	}
	if run.DryRun {
		v.Test, v.Real = true, !s.Config.DryRun
		if v.Mails, err = s.Store.ShownMail(ctx, run.ID); err != nil {
			return err
		}
	}
	return s.render(w, r, http.StatusOK, "status", v.Headline, run, v)
}

func sent(n int, dry bool) string {
	switch {
	case n == 0 || dry:
		return "No company was contacted."
	case n == 1:
		return "One company was contacted before that."
	}
	return number(n) + " companies were contacted before that."
}

// way is where a run is and what comes next, with dates.
func (s *Server) way(run *store.Run, sum *results.Summary, write mail.Writer, left int) []milestone {
	days := int(s.Config.ReplyWait / day)
	out := []milestone{{Title: "You signed", Text: mail.Date(run.SignedAt), Done: true}}

	switch run.State {
	case store.StateQueued:
		out = append(out, milestone{Title: "Your place in the queue", Text: "It starts by itself.", Now: true},
			milestone{Title: "Your requests go out", Text: "In small groups through the day, so that the emails don't look like spam."})
	case store.StateSending:
		total := sum.All.Total + sum.Planned
		out = append(out, milestone{Title: "Your requests go out", Text: "The last one goes out around " + mail.Date(write.Sent(left)) + ".", Now: true,
			Meter: newMeter("Requests sent", number(sum.All.Total)+" of "+number(total), sum.All.Total, total)})
	default:
		out = append(out, milestone{Title: "Your requests went out", Text: mail.Date(run.SentAt), Done: true})
	}

	switch run.State {
	case store.StateWaiting:
		today := min(days, int(s.now().Sub(run.SentAt)/day)+1)
		out = append(out, milestone{Title: "The companies answer", Text: "They have one month, and some are late. If everybody has answered, it goes faster.", Now: true,
			Meter: newMeter("Waiting time", "Day "+number(today)+" of "+number(days), today, days)})
	case store.StateComplete:
		out = append(out, milestone{Title: "The companies answered", Text: "Expunge waited up to " + number(days) + " days for them.", Done: true})
	default:
		out = append(out, milestone{Title: "The companies answer", Text: "They have one month. Expunge waits " + number(days) + " days, because some are late."})
	}

	if run.State == store.StateComplete {
		out = append(out, milestone{Title: "Your summary", Text: mail.Date(run.FinishedAt), Done: true})
	} else {
		out = append(out, milestone{Title: "Your summary", Text: "Around " + mail.Date(write.Expected(run, left)) + ", by email and here."})
	}
	last := milestone{Title: "Expunge forgets you", Text: number(int(s.Config.DeleteAfter/day)) + " days after that, everything about you is deleted here."}
	if run.State == store.StateComplete {
		last.Text, last.Now = "On "+mail.Date(run.FinishedAt.Add(s.Config.DeleteAfter))+", everything about you is deleted here.", true
	}
	return append(out, last)
}

// personal is somebody's personal link.
func (s *Server) personal(run *store.Run) string {
	if run.Link == "" {
		return ""
	}
	return s.Config.URL("t/" + run.Link)
}

// startReal turns a test run into the draft of a real one.
func (s *Server) startReal(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, !s.Config.DryRun) {
		return nil
	}
	if err := s.Store.StartForReal(r.Context(), run.ID); err != nil {
		return err
	}
	s.Wake()
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

// showMail shows an email of a test run the way it would arrive.
func (s *Server) showMail(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	mails, err := s.Store.ShownMail(r.Context(), run.ID)
	if err != nil {
		return err
	}
	for _, m := range mails {
		if strconv.FormatInt(m.ID, 10) == r.PathValue("id") {
			return email(w, m.Message)
		}
	}
	return s.message(w, r, http.StatusNotFound, "This email doesn't exist any more", "Maybe there is a newer one.")
}

// ---- my data ----

// fact is one row of what is stored.
type fact struct{ Name, Value string }

type dataView struct {
	Facts     []fact
	Masked    bool
	Link      string
	Contacted int
	Running   bool
	Removed   time.Time
	Error     string
}

func (s *Server) showData(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, run.ID != "") { // there is nothing yet
		return nil
	}
	return s.renderData(w, r, run, http.StatusOK, "")
}

func (s *Server) renderData(w http.ResponseWriter, r *http.Request, run *store.Run, status int, problem string) error {
	p, err := s.Store.Progress(r.Context(), run.ID)
	if err != nil {
		return err
	}
	v := dataView{Facts: facts(run), Masked: !run.SubmittedAt.IsZero(), Link: s.personal(run), Contacted: p.Done, Running: run.State.Running(), Error: problem}
	if !run.SignedAt.IsZero() {
		v.Facts = append(v.Facts, fact{"Authorization", "signed on " + mail.Date(run.SignedAt)})
	}
	if run.Over() {
		v.Removed = run.FinishedAt.Add(s.Config.DeleteAfter)
	}
	return s.render(w, r, status, "data", "My data", run, v)
}

// facts lists what somebody entered, masked as soon as the form is closed.
func facts(run *store.Run) []fact {
	d := run.Details
	if !run.SubmittedAt.IsZero() {
		d = d.Masked()
	}
	var out []fact
	add := func(name, value string) {
		if value != "" {
			out = append(out, fact{name, value})
		}
	}
	add("Name", d.FullName())
	add("Previous names", strings.Join(d.PreviousNames, ", "))
	add("Email address", d.Email)
	add("Other email addresses", strings.Join(d.OtherEmails, ", "))
	add("Country", person.CountryName(d.Country))
	add("Phone", d.Phone)
	add("Address", strings.Join(filled(d.Street, d.PostalCode, d.City, d.State), ", "))
	add("Previous addresses", strings.Join(d.PreviousAddresses, "; "))
	if t, err := time.ParseInLocation(time.DateOnly, d.BirthDate, time.Local); err == nil {
		d.BirthDate = mail.Date(t)
	}
	add("Date of birth", d.BirthDate)
	return out
}

func filled(values ...string) []string {
	var out []string
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if err := s.Store.Cancel(r.Context(), run.ID); err != nil {
		return err
	}
	s.Wake()
	http.Redirect(w, r, "/status", http.StatusSeeOther)
	return nil
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, run.ID != "") {
		return nil
	}
	if r.PostFormValue("sure") != "yes" {
		return s.renderData(w, r, run, http.StatusUnprocessableEntity, "Please tick the box first. This can't be undone.")
	}
	if err := s.Store.Delete(r.Context(), run.ID); err != nil {
		return err
	}
	s.Wake()
	s.setCookie(w, personCookie, "", 0)
	http.Redirect(w, r, "/?m=deleted", http.StatusSeeOther)
	return nil
}

// ---- pages for everybody ----

type privacyView struct {
	Provider    string
	OfferUS     bool
	KeepDays    int
	MemoryDays  int
	SessionDays int
	Reach       reach
}

func (s *Server) privacy(w http.ResponseWriter, r *http.Request) error {
	run, err := s.run(r)
	if err != nil {
		run = nil
	}
	write, err := s.writer(r)
	if err != nil {
		return err
	}
	v := privacyView{Provider: "Google (Gmail)", OfferUS: s.Config.OfferUS, KeepDays: int(s.Config.DeleteAfter / day), MemoryDays: int(store.ContactMemory / day),
		SessionDays: int(store.SessionLife / day), Reach: s.reach(write)}
	if !strings.HasSuffix(s.Config.Mail.SMTPHost, ".gmail.com") {
		v.Provider = "the email provider at " + s.Config.Mail.SMTPHost
	}
	return s.render(w, r, http.StatusOK, "privacy", "Privacy notice", run, v)
}

// example is where the links in example emails lead.
func (s *Server) example(w http.ResponseWriter, r *http.Request) error {
	return s.message(w, r, http.StatusOK, "This is only an example", "In a real email, this link leads to the right place. The person and the numbers are made up.")
}
