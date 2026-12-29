package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ricolehn/expunge/internal/letter"
	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

// place is the page where a run goes on.
func (s *Server) place(run *store.Run) string {
	switch {
	case run.State == store.StateComplete:
		return "/result"
	case run.State != store.StateDraft:
		return "/status"
	case run.SubmittedAt.IsZero():
		if first := missing(run.Details); first != "" {
			return "/details/" + string(first)
		}
		return "/details/check"
	case run.ConfirmedAt.IsZero():
		return "/email"
	case s.Config.OfferUS && run.USChosenAt.IsZero():
		return "/us"
	}
	return "/sign"
}

// missing is the first part of the form that still needs something.
func missing(d person.Details) person.Step {
	switch {
	case d.FirstName == "" || d.LastName == "" || person.CountryName(d.Country) == "":
		return person.StepName
	case d.Email == "":
		return person.StepContact
	}
	return ""
}

// here reports whether a page fits the run, and otherwise leads to the one
// that does.
func (s *Server) here(w http.ResponseWriter, r *http.Request, run *store.Run, fits bool) bool {
	if !fits {
		http.Redirect(w, r, s.place(run), http.StatusSeeOther)
	}
	return fits
}

// step is one of the dots above a page.
type step struct {
	Name          string
	Done, Current bool
}

// steps are the dots above the pages up to the signature, and nothing on
// other pages.
func (s *Server) steps(run *store.Run, page string) []step {
	names := []string{"Details", "Email", "Sign"}
	at := map[string]int{"details": 0, "check": 0, "email": 1, "sign": 2}
	if s.Config.OfferUS {
		names = []string{"Details", "Email", "US companies", "Sign"}
		at["us"], at["sign"] = 2, 3
	}
	now, ok := at[page]
	if !ok || run.State != store.StateDraft {
		return nil
	}
	return dots(names, now)
}

func dots(names []string, now int) []step {
	var out []step
	for i, name := range names {
		out = append(out, step{Name: name, Done: i < now, Current: i == now})
	}
	return out
}

// ---- how many companies ----

// count returns how many companies are contacted for somebody in a country,
// and how many more there are in the US.
func (s *Server) count(country string) (always, us int) {
	for _, b := range worker.Select(s.Config, s.Brokers, country, true) {
		if b.US() {
			us++
		} else {
			always++
		}
	}
	return always, us
}

// reach says in words how many companies there are for all countries together.
type reach struct {
	Always, US, Longer string
	Most               int // companies for one person
}

func (s *Server) reach() reach {
	var always, us, longer span
	most := 0
	for _, c := range person.Countries {
		a, u := s.count(c.Code)
		if most = max(most, a); s.Config.OfferUS {
			most = max(most, a+u)
		}
		always.add(a)
		us.add(u)
		longer.add(mail.SendingDays(s.Config, a+u) - mail.SendingDays(s.Config, a))
	}
	days := longer.String()
	if days == "1" {
		days += " day"
	} else {
		days += " days"
	}
	return reach{Always: always.about(5), US: us.about(50), Longer: days, Most: most}
}

type span struct {
	low, high int
	any       bool
}

func (p *span) add(n int) {
	if !p.any || n < p.low {
		p.low = n
	}
	p.high, p.any = max(p.high, n), true
}

func (p span) String() string {
	if p.low == p.high {
		return number(p.low)
	}
	return number(p.low) + " to " + number(p.high)
}

func (p span) about(unit int) string {
	round := func(n int) int { return max(min(n, unit), (n+unit/2)/unit*unit) }
	return "about " + span{low: round(p.low), high: round(p.high)}.String()
}

// ---- details ----

type detailsView struct {
	Step        string
	Number, Of  int
	D           person.Details
	Bad         map[string]string
	Countries   []person.Country
	CountryName string
	Back        string
	Query       string
	Reach       reach
	WhyTitle    string
	WhyText     string
}

// field is one input of the form with everything that belongs to it.
type field struct {
	Name, Label, Kind, Value, Autocomplete, Hint string
	Required                                     bool
	Bad                                          string // what is wrong with it
}

func newField(name, label, kind, value, autocomplete, hint string, required bool, bad map[string]string) field {
	return field{name, label, kind, value, autocomplete, hint, required, bad[name]}
}

// Describe names the texts a screen reader reads together with the input.
func (f field) Describe() string {
	var ids []string
	if f.Hint != "" {
		ids = append(ids, f.Name+"-hint")
	}
	if f.Bad != "" {
		ids = append(ids, f.Name+"-error")
	}
	return strings.Join(ids, " ")
}

// Rows is the height of an input for several lines.
func (f field) Rows() int { return min(8, max(2, strings.Count(f.Value, "\n")+2)) }

const checkStep = "check"

func editable(run *store.Run) bool { return run.State == store.StateDraft && run.SubmittedAt.IsZero() }

func (s *Server) showDetails(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, editable(run)) {
		return nil
	}
	name := r.PathValue("step")
	if name == checkStep && !s.here(w, r, run, missing(run.Details) == "") {
		return nil
	}
	return s.renderDetails(w, r, run, http.StatusOK, name, nil)
}

func (s *Server) renderDetails(w http.ResponseWriter, r *http.Request, run *store.Run, status int, name string, bad map[string]string) error {
	names := []string{}
	for _, st := range person.Steps {
		names = append(names, string(st))
	}
	names = append(names, checkStep)
	v := detailsView{Step: name, Of: len(names), D: run.Details, Bad: bad, Countries: person.Countries, CountryName: person.CountryName(run.Details.Country), Reach: s.overall}
	for i, n := range names {
		if n == name {
			v.Number = i + 1
			if i > 0 {
				v.Back = "/details/" + names[i-1]
			}
		}
	}
	if v.Number == 0 {
		return s.message(w, r, http.StatusNotFound, "This page doesn't exist", "The address may be incomplete.")
	}
	if r.URL.Query().Get("then") == checkStep {
		v.Back, v.Query = "/details/check", "?then=check"
	}
	v.WhyTitle, v.WhyText = mail.Why(s.Config, v.Reach.Most)
	if name == checkStep {
		return s.render(w, r, status, "check", "Check your details", run, v)
	}
	return s.render(w, r, status, "details", "Your details", run, v)
}

func (s *Server) saveDetails(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, editable(run)) {
		return nil
	}
	if err := r.ParseForm(); err != nil {
		return s.message(w, r, http.StatusBadRequest, "This was too much", "The form holds more text than Expunge accepts. Please go back and shorten it.")
	}
	name := r.PathValue("step")
	next := checkStep
	for i, st := range person.Steps {
		if string(st) == name && i+1 < len(person.Steps) && r.URL.Query().Get("then") != checkStep {
			next = string(person.Steps[i+1])
		}
	}
	lines := func(field string) []string { return strings.Split(r.PostForm.Get(field), "\n") }
	bad := run.Details.Merge(person.Step(name), person.Details{
		FirstName: r.PostForm.Get("first_name"), LastName: r.PostForm.Get("last_name"), PreviousNames: lines("previous_names"), Country: r.PostForm.Get("country"),
		Email: r.PostForm.Get("email"), OtherEmails: lines("other_emails"), Phone: r.PostForm.Get("phone"),
		Street: r.PostForm.Get("street"), City: r.PostForm.Get("city"), State: r.PostForm.Get("state"), PostalCode: r.PostForm.Get("postal_code"),
		PreviousAddresses: lines("previous_addresses"), BirthDate: r.PostForm.Get("birth_date"),
	}, s.Config.Mail.Address)
	if len(bad) > 0 {
		return s.renderDetails(w, r, run, http.StatusUnprocessableEntity, name, bad)
	}
	if err := s.Store.SaveDetails(r.Context(), run.ID, run.Details); err != nil {
		return err
	}
	http.Redirect(w, r, "/details/"+next, http.StatusSeeOther)
	return nil
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	return s.sendLink(w, r, s.Store.Submit(r.Context(), run.ID, s.confirmation), "")
}

func (s *Server) startOver(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if err := s.Store.StartOver(r.Context(), run.ID); err != nil {
		return err
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return nil
}

// ---- email address ----

func (s *Server) confirmation(run *store.Run, secret string) store.Message {
	return mail.Writer{Config: s.Config}.Confirm(run, secret)
}

var emailNotes = map[string]string{
	"sent":    "A new link is on its way. The old one doesn't work any more.",
	"changed": "The address is changed, and a link is on its way to it.",
	"wait":    "Please wait a moment. You can get one link per minute and five per day.",
}

type emailView struct {
	Masked string
	Note   string
	Email  string // what somebody typed, if it was wrong
	Error  string
	Mails  []store.Mail // in a dry run
}

func (s *Server) showEmail(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	return s.renderEmail(w, r, run, http.StatusOK, emailView{Note: emailNotes[r.URL.Query().Get("m")]})
}

func (s *Server) renderEmail(w http.ResponseWriter, r *http.Request, run *store.Run, status int, v emailView) error {
	if !s.here(w, r, run, s.place(run) == "/email") {
		return nil
	}
	v.Masked = run.Details.Masked().Email
	if run.DryRun {
		mails, err := s.Store.ShownMail(r.Context(), run.ID)
		if err != nil {
			return err
		}
		v.Mails = mails[:min(1, len(mails))] // older links don't work any more
	}
	return s.render(w, r, status, "email", "Confirm your email address", run, v)
}

func (s *Server) sendLink(w http.ResponseWriter, r *http.Request, err error, note string) error {
	if errors.Is(err, store.ErrTooMany) {
		note = "wait"
	} else if err != nil {
		return err
	}
	s.Wake()
	to := "/email"
	if note != "" {
		to += "?m=" + note
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
	return nil
}

func (s *Server) resendEmail(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	return s.sendLink(w, r, s.Store.ResendConfirmation(r.Context(), run.ID, s.confirmation), "sent")
}

func (s *Server) changeEmail(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	email := strings.TrimSpace(r.PostFormValue("email"))
	if bad := person.CheckEmail(email, s.Config.Mail.Address); bad != "" {
		return s.renderEmail(w, r, run, http.StatusUnprocessableEntity, emailView{Email: email, Error: bad})
	}
	return s.sendLink(w, r, s.Store.ChangeEmail(r.Context(), run.ID, email, s.confirmation), "changed")
}

type confirmView struct{ Masked, Action string }

// showConfirm is where the link in the email leads. Mail programs open links
// on their own, so only the button on this page confirms the address.
func (s *Server) showConfirm(w http.ResponseWriter, r *http.Request) error {
	run, err := s.Store.Confirmation(r.Context(), r.PathValue("secret"))
	if err != nil {
		return s.badLink(w, r, err)
	}
	if !run.ConfirmedAt.IsZero() {
		return s.confirmed(w, r, run)
	}
	return s.render(w, r, http.StatusOK, "confirm", "Confirm your email address", nil, confirmView{Masked: run.Details.Masked().Email, Action: "/confirm/" + r.PathValue("secret")})
}

func (s *Server) confirm(w http.ResponseWriter, r *http.Request) error {
	run, err := s.Store.ConfirmEmail(r.Context(), r.PathValue("secret"))
	if err != nil {
		return s.badLink(w, r, err)
	}
	return s.confirmed(w, r, run)
}

func (s *Server) badLink(w http.ResponseWriter, r *http.Request, err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return s.message(w, r, http.StatusGone, "This link doesn't work any more", "A link works for 48 hours, and only the newest one works. Open Expunge to go on or to get a new link.")
	case errors.Is(err, store.ErrEmailBusy):
		return s.busy(w, r)
	}
	return err
}

func (s *Server) busy(w http.ResponseWriter, r *http.Request) error {
	return s.message(w, r, http.StatusConflict, "There is already a run for this email address", "Two runs at the same time would write to every company twice. Please wait until the other one is complete.")
}

// confirmed leads on. Somebody who opened the link on their phone may not be
// logged in there.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if mine, err := s.run(r); err == nil && mine.ID == run.ID {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}
	return s.message(w, r, http.StatusOK, "Your email address is confirmed", "Go back to the page where you are logged in, or log in here with your token. The next step is your authorization. Nothing is sent to any company before that.")
}

// ---- US companies ----

type usView struct {
	Reach   reach
	Country string
	Always  int
	US      int
	Chosen  bool
	Queued  bool
}

// mayChooseUS says when the choice is open: from the confirmed address until
// sending starts.
func (s *Server) mayChooseUS(run *store.Run) bool {
	return s.Config.OfferUS && (run.State == store.StateQueued || run.State == store.StateDraft && !run.ConfirmedAt.IsZero())
}

func (s *Server) showUS(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, s.mayChooseUS(run)) {
		return nil
	}
	v := usView{Reach: s.overall, Country: person.CountryName(run.Details.Country), Chosen: run.US, Queued: run.State == store.StateQueued}
	v.Always, v.US = s.count(run.Details.Country)
	return s.render(w, r, http.StatusOK, "us", "Also contact US companies?", run, v)
}

func (s *Server) chooseUS(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	if !s.here(w, r, run, s.mayChooseUS(run)) {
		return nil
	}
	us := r.PostFormValue("us") == "yes"
	if run.State == store.StateQueued {
		// The signed authorization names the choice, so a new choice only
		// counts with a new signature.
		http.Redirect(w, r, "/sign?us="+yesNo(us), http.StatusSeeOther)
		return nil
	}
	if err := s.Store.ChooseUS(r.Context(), run.ID, us); err != nil {
		return err
	}
	http.Redirect(w, r, "/sign", http.StatusSeeOther)
	return nil
}

func yesNo(yes bool) string {
	if yes {
		return "yes"
	}
	return "no"
}

// ---- authorization ----

// signature is what somebody entered to sign.
type signature struct {
	Name       string
	Agreed     bool
	NameError  string
	AgreeError string
}

func (g signature) Bad() bool { return g.NameError != "" || g.AgreeError != "" }

func readSignature(r *http.Request, run *store.Run) signature {
	g := signature{Name: strings.Join(strings.Fields(r.PostFormValue("name")), " "), Agreed: r.PostFormValue("agree") == "yes"}
	if !g.Agreed {
		g.AgreeError = "Please tick the box if you agree."
	}
	switch {
	case g.Name == "":
		g.NameError = "Please type your first and last name."
	case !person.SameName(g.Name, run.Details.FullName()):
		g.NameError = "This isn't the name you entered in your details. Please type your first and last name the same way."
	}
	return g
}

// authorization is the text somebody signs, in paragraphs. It is stored with
// the signature. The letter to the companies quotes the first one.
func (s *Server) authorization(run *store.Run, us bool) []string {
	always, american := s.count(run.Details.Country)
	choice := "US companies: no."
	if us {
		choice = fmt.Sprintf("US companies: yes, about %s more.", number(american))
	}
	return []string{
		letter.Authorization,
		fmt.Sprintf("This covers about %s European and worldwide companies. %s Each of them receives the details I entered: %s.", number(always), choice, entered(run.Details)),
		"Expunge may open confirmation links that the companies send. It may not agree to anything else in my name.",
		"The details are my own. I don't sign for somebody else.",
		"I can stop this at any time. Emails that are already sent can't be taken back.",
	}
}

// entered names the kinds of details somebody gave, not the details.
func entered(d person.Details) string {
	kinds := []string{"name", "email address", "country"}
	for _, k := range []struct {
		given bool
		name  string
	}{
		{len(d.PreviousNames) > 0, "previous names"}, {len(d.OtherEmails) > 0, "other email addresses"}, {d.Phone != "", "phone number"},
		{d.Street+d.City+d.State+d.PostalCode != "", "address"}, {len(d.PreviousAddresses) > 0, "previous addresses"}, {d.BirthDate != "", "date of birth"},
	} {
		if k.given {
			kinds = append(kinds, k.name)
		}
	}
	return strings.Join(kinds[:len(kinds)-1], ", ") + " and " + kinds[len(kinds)-1]
}

type signView struct {
	Text      []string
	US        bool
	Offered   bool
	Queued    bool // a new authorization for somebody who is already waiting
	Companies int
	Signature signature
	WhyTitle  string
	WhyText   string
	Subject   string
	Letter    string
}

// maySign says when there is something to sign: at the end of the form, or
// while waiting in the queue if the choice about US companies changes.
func (s *Server) maySign(run *store.Run, us bool) bool {
	return s.place(run) == "/sign" || run.State == store.StateQueued && s.mayChooseUS(run) && us != run.US
}

func (s *Server) showSign(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	us := run.US
	if run.State == store.StateQueued && r.URL.Query().Has("us") {
		us = r.URL.Query().Get("us") == "yes"
	}
	if !s.here(w, r, run, s.maySign(run, us)) {
		return nil
	}
	return s.renderSign(w, r, run, http.StatusOK, us, signature{})
}

func (s *Server) renderSign(w http.ResponseWriter, r *http.Request, run *store.Run, status int, us bool, sig signature) error {
	v := signView{Text: s.authorization(run, us), US: us, Offered: s.Config.OfferUS, Queued: run.State == store.StateQueued, Signature: sig}
	always, american := s.count(run.Details.Country)
	if v.Companies = always; us {
		v.Companies += american
	}
	if v.Companies == 0 {
		return s.message(w, r, http.StatusOK, "There is no company to contact", "With the current settings, no company on the list accepts emails from people in your country. Please tell the person who runs this site.")
	}
	v.WhyTitle, v.WhyText = mail.Why(s.Config, v.Companies)
	var err error
	if v.Subject, v.Letter, err = (letter.Letter{Country: run.Details.Country, Tag: run.Tag, SignedAt: s.now()}).Show(run.Details.Masked(), s.Config.Mail.PlusAddress(run.Tag), "Example Company"); err != nil {
		return err
	}
	return s.render(w, r, status, "sign", "Your authorization", run, v)
}

func (s *Server) sign(w http.ResponseWriter, r *http.Request, run *store.Run) error {
	// The page names a choice about US companies. If it was changed in another
	// tab since then, the store refuses this signature.
	us := r.PostFormValue("us") == "yes"
	if !s.here(w, r, run, s.maySign(run, us)) {
		return nil
	}
	sig := readSignature(r, run)
	if sig.Bad() {
		return s.renderSign(w, r, run, http.StatusUnprocessableEntity, us, sig)
	}
	save := s.Store.Sign
	if run.State == store.StateQueued {
		save = s.Store.ChangeUS
	}
	err := save(r.Context(), run.ID, sig.Name, strings.Join(s.authorization(run, us), "\n"), us)
	if errors.Is(err, store.ErrEmailBusy) {
		return s.busy(w, r)
	}
	if err != nil {
		return err
	}
	s.Wake()
	http.Redirect(w, r, "/status", http.StatusSeeOther)
	return nil
}
