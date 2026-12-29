package web

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

const day = 24 * time.Hour

// line is one row of the numbers: a name, a bar and a figure.
type line struct {
	Title   string
	Count   int
	Percent float64 // of all contacted companies
	Meaning string
	Items   []results.Item
	Links   bool // the person can go on alone at these companies
}

// lines lists every group, also the empty ones, so that everyone can check
// that they add up.
func lines(s results.Section, live bool) []line {
	var out []line
	for _, g := range results.Groups {
		l := line{Title: g.Title(), Count: s.Counts[g], Meaning: g.Meaning(), Items: s.Items[g], Links: g == results.Skipped}
		if live && g == results.NoResponse {
			l.Title = "No response yet"
		}
		if s.Total > 0 {
			l.Percent = 100 * float64(l.Count) / float64(s.Total)
		}
		out = append(out, l)
	}
	return out
}

// meter is how far something is.
type meter struct {
	Label   string
	Text    string
	Done    int
	Total   int
	Percent float64
}

func newMeter(label, text string, done, total int) *meter {
	done = max(0, min(done, total))
	m := &meter{Label: label, Text: text, Done: done, Total: total}
	if total > 0 {
		m.Percent = 100 * float64(done) / float64(total)
	}
	return m
}

type statusView struct {
	State     string
	Headline  string
	Text      string
	Phases    []step
	Meter     *meter
	Expected  time.Time
	Paused    time.Time
	Numbers   []line
	US        bool
	CanChange bool
	WhyTitle  string
	WhyText   string
	Removed   time.Time
	Mails     []store.Mail
}

func (s *Server) summary(ctx context.Context, run *store.Run) (*results.Summary, error) {
	requests, err := s.Store.Requests(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	return results.Summarize(requests), nil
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
	v := statusView{State: string(run.State), US: run.US, CanChange: s.mayChooseUS(run)}
	left := sum.Planned
	at := 0
	switch run.State {
	case store.StateQueued:
		pos, err := s.Store.QueuePosition(ctx, run.ID)
		if err != nil {
			return err
		}
		v.Headline = "You are number " + number(pos) + " in the queue"
		v.Text = "Expunge sends requests for " + mail.People(s.Config.MaxActive) + " at a time. It starts by itself when it's your turn, and you'll get an email then."
		if pos <= 1 {
			v.Headline = "You are next"
		}
		always, american := s.count(run.Details.Country)
		if left = always; run.US {
			left += american
		}
	case store.StateSending:
		at = 1
		total := sum.All.Total + sum.Planned
		v.Headline = "Your requests are being sent"
		v.Text = "Expunge sends them in small groups through the day, so that the emails don't look like spam. You don't need to do anything."
		v.Meter = newMeter("Requests sent", number(sum.All.Total)+" of "+number(total), sum.All.Total, total)
		if !s.Config.DryRun {
			if v.Paused, _, err = worker.Paused(ctx, s.Store); err != nil {
				return err
			}
		}
	case store.StateWaiting:
		at = 2
		days := int(s.Config.ReplyWait / day)
		today := min(days, int(s.now().Sub(run.SentAt)/day)+1)
		v.Headline = "Waiting for answers"
		v.Text = "All requests are sent. Expunge reads the answers every hour. If every company has given a final answer, your summary comes sooner."
		v.Meter = newMeter("Waiting time", "Day "+number(today)+" of "+number(days), today, days)
	case store.StateCancelled:
		v.Headline = "Your run is cancelled"
		v.Text = "Nothing more is sent, and answers aren't read any more. " + sent(sum.All.Total)
		v.Removed = run.FinishedAt.Add(s.Config.DeleteAfter)
	}
	if run.State != store.StateCancelled {
		v.WhyTitle, v.WhyText = mail.Why(s.Config, sum.All.Total+left)
		v.Expected = mail.Expected(s.Config, run, left, s.now())
		v.Phases = dots([]string{"Queue", "Sending", "Waiting", "Summary"}, at)
	}
	if sum.All.Total > 0 && run.State != store.StateCancelled {
		v.Numbers = lines(sum.All, true)
	}
	if v.Mails, err = s.shown(ctx, run); err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "status", v.Headline, run, v)
}

func sent(n int) string {
	switch n {
	case 0:
		return "No company was contacted."
	case 1:
		return "One company was contacted before that."
	}
	return number(n) + " companies were contacted before that."
}

// shown lists the emails of a dry run, which nobody gets.
func (s *Server) shown(ctx context.Context, run *store.Run) ([]store.Mail, error) {
	if !run.DryRun {
		return nil, nil
	}
	return s.Store.ShownMail(ctx, run.ID)
}

// region has the results of one part of the companies.
type region struct {
	Title string
	Total int
	Lines []line
	Items []results.Item // all of them
	Links bool
}

type resultView struct {
	Total    int
	Lines    []line
	Regions  []region // Europe and the US apart, if there are US companies
	Reported string
	Removed  time.Time
	Mails    []store.Mail
}

func (s *Server) showResult(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, s.place(run) == "/result") {
		return nil
	}
	sum, err := s.summary(r.Context(), run)
	if err != nil {
		return err
	}
	v := resultView{Total: sum.All.Total, Lines: lines(sum.All, false), Reported: mail.ReportedNote, Removed: run.FinishedAt.Add(s.Config.DeleteAfter)}
	if sum.US.Total > 0 || run.DryRun {
		v.Regions = append(v.Regions, region{Title: "European and worldwide companies", Total: sum.Europe.Total, Lines: lines(sum.Europe, false), Items: sum.Europe.All()})
	}
	if sum.US.Total > 0 {
		v.Regions = append(v.Regions, region{Title: "US companies", Total: sum.US.Total, Lines: lines(sum.US, false), Items: sum.US.All()})
	}
	if v.Mails, err = s.shown(r.Context(), run); err != nil {
		return err
	}
	return s.render(w, r, http.StatusOK, "result", "Your results", run, v)
}

// ---- my data ----

// fact is one row of what is stored.
type fact struct{ Name, Value string }

type dataView struct {
	Facts     []fact
	Contacted int
	Running   bool
	Removed   time.Time
	Error     string
}

func (s *Server) showData(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	return s.renderData(w, r, run, http.StatusOK, "")
}

func (s *Server) renderData(w http.ResponseWriter, r *http.Request, run *store.Run, status int, problem string) error {
	sum, err := s.summary(r.Context(), run)
	if err != nil {
		return err
	}
	v := dataView{Contacted: sum.All.Total, Running: run.State.Running(), Error: problem, Facts: facts(run)}
	if !run.FinishedAt.IsZero() {
		v.Removed = run.FinishedAt.Add(s.Config.DeleteAfter)
	}
	return s.render(w, r, status, "data", "My data", run, v)
}

// facts lists what is stored about somebody, masked as soon as the form is
// submitted.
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
	add("Country", person.CountryName(d.Country))
	add("Email address", d.Email)
	add("Other email addresses", strings.Join(d.OtherEmails, ", "))
	add("Phone", d.Phone)
	add("Address", strings.Join(filled(d.Street, d.PostalCode, d.City, d.State), ", "))
	add("Previous addresses", strings.Join(d.PreviousAddresses, "; "))
	add("Date of birth", d.BirthDate)
	if !run.SignedAt.IsZero() {
		add("Authorization", "signed on "+mail.Date(run.SignedAt))
	}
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
	if r.PostFormValue("sure") != "yes" {
		return s.renderData(w, r, run, http.StatusUnprocessableEntity, "Please tick the box first. This can't be undone.")
	}
	if err := s.Store.Delete(r.Context(), run.ID); err != nil {
		return err
	}
	s.Wake()
	s.setCookie(w, "", -1)
	http.Redirect(w, r, "/?m=deleted", http.StatusSeeOther)
	return nil
}

// ---- privacy notice ----

type privacyView struct {
	Provider   string
	OfferUS    bool
	KeepDays   int
	MemoryDays int
	Reach      reach
}

func (s *Server) privacy(w http.ResponseWriter, r *http.Request) error {
	run, err := s.run(r)
	if err != nil {
		run = nil
	}
	v := privacyView{Provider: "Google (Gmail)", OfferUS: s.Config.OfferUS, KeepDays: int(s.Config.DeleteAfter / day), MemoryDays: int(store.ContactMemory / day), Reach: s.overall}
	if !strings.HasSuffix(s.Config.Mail.SMTPHost, ".gmail.com") {
		v.Provider = "the email provider at " + s.Config.Mail.SMTPHost
	}
	return s.render(w, r, http.StatusOK, "privacy", "Privacy notice", run, v)
}
