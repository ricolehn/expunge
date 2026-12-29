package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/worker"
)

func (p program) say(format string, args ...any) { _, _ = fmt.Fprintf(p.out, format+"\n", args...) }

// table prints rows of cells in columns.
func (p program) table(rows [][]string) error {
	t := tabwriter.NewWriter(p.out, 0, 0, 3, ' ', 0)
	for _, r := range rows {
		_, _ = fmt.Fprintln(t, strings.Join(r, "\t"))
	}
	return t.Flush()
}

func date(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ---- tokens ----

func (p program) tokenCreate(ctx context.Context, c *config.Config, s *store.Store, args []string) error {
	f := flag.NewFlagSet("token create", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	label := f.String("label", "", "")
	if err := f.Parse(args); err != nil || f.NArg() > 0 || strings.TrimSpace(*label) == "" {
		return errors.New(`please say whom the token is for: expunge token create --label "Alice"`)
	}
	t, secret, err := s.CreateToken(ctx, strings.TrimSpace(*label))
	if err != nil {
		return err
	}
	p.showToken(c, t, secret)
	return nil
}

func (p program) showToken(c *config.Config, t store.Token, secret string) {
	p.say("Token for %s: %s", t.Label, secret)
	p.say("Website:   %s", c.BaseURL)
	p.say("")
	p.say("This is the only time the token is shown. Send it over a private channel:")
	p.say("whoever has it can log in as this person.")
	if t.UsedAt.IsZero() {
		p.say("It works until %s if nobody uses it before that.", date(t.ExpiresAt))
	}
	p.say("Its ID for other commands is %s.", t.ID)
}

func (p program) tokenList(ctx context.Context, _ *config.Config, s *store.Store, _ []string) error {
	tokens, err := s.Tokens(ctx)
	if err != nil {
		return err
	}
	rows := [][]string{{"TOKEN ID", "LABEL", "STATUS", "CREATED", "EXPIRES", "RUN ID", "RUN"}}
	for _, t := range tokens {
		expires := date(t.ExpiresAt)
		if t.Status(s.Now()) == "used" {
			expires = "-"
		}
		rows = append(rows, []string{t.ID, t.Label, t.Status(s.Now()), date(t.CreatedAt), expires, dash(t.RunID), dash(string(t.RunState))})
	}
	return p.table(rows)
}

func (p program) tokenRevoke(ctx context.Context, _ *config.Config, s *store.Store, args []string) error {
	id, err := one(args, "token ID")
	if err != nil {
		return err
	}
	if err := s.RevokeToken(ctx, id); err != nil {
		return missing(err, "token", id)
	}
	p.say("Nobody can log in with this token any more.")
	tokens, err := s.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if t.ID == id && t.RunState.Running() {
			p.say("The run goes on. To stop it: expunge run cancel %s", t.RunID)
		}
	}
	return nil
}

func (p program) tokenReplace(ctx context.Context, c *config.Config, s *store.Store, args []string) error {
	id, err := one(args, "token ID")
	if err != nil {
		return err
	}
	t, secret, err := s.ReplaceToken(ctx, id)
	if err != nil {
		return missing(err, "token", id)
	}
	p.say("The old token has stopped working.")
	p.showToken(c, t, secret)
	return nil
}

func missing(err error, what, id string) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("there is no %s %q", what, id)
	}
	return err
}

// ---- overview ----

func (p program) status(ctx context.Context, c *config.Config, s *store.Store, _ []string) error {
	if c.DryRun {
		p.say("Mode:           dry run, nothing is sent")
	} else {
		p.say("Mode:           real emails")
	}
	until, why, err := worker.Paused(ctx, s)
	if err != nil {
		return err
	}
	if until.IsZero() {
		p.say("Sending:        not paused")
	} else {
		p.say("Sending:        paused until %s UTC, because %s", until.UTC().Format("2006-01-02 15:04"), why)
		p.say("                To go on earlier: expunge resume")
	}
	recent, err := s.Recent(ctx)
	if err != nil {
		return err
	}
	p.say("Last 24 hours:  %d of %d emails to companies", recent, c.DailyTotal)
	t, err := s.AllTotals(ctx)
	if err != nil {
		return err
	}
	p.say("Finished runs:  %d, with %d companies contacted, %d deleted, %d no data, %d rejected,", t.Runs, t.Contacted, t.Deleted, t.NoData, t.Rejected)
	p.say("                %d no response, %d skipped, %d open or unclear, %d not delivered", t.NoResponse, t.Skipped, t.Open, t.NotDelivered)
	p.say("")

	labels := map[string]string{}
	tokens, err := s.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		labels[t.RunID] = t.Label
	}
	runs, err := s.Runs(ctx)
	if err != nil {
		return err
	}
	rows := [][]string{{"RUN ID", "LABEL", "STATE", "SENT", "SINCE", "ANSWERS READ"}}
	for _, r := range runs {
		state, since := string(r.State), r.CreatedAt
		switch r.State {
		case store.StateQueued:
			since = r.QueuedAt
		case store.StateSending:
			since = r.StartedAt
		case store.StateWaiting:
			since = r.SentAt
		case store.StateComplete, store.StateCancelled:
			since = r.FinishedAt
		}
		if r.Deleting {
			state = "being deleted"
		}
		if r.DryRun {
			state += " (dry run)"
		}
		n, err := s.Progress(ctx, r.ID)
		if err != nil {
			return err
		}
		sent, read := "-", "-"
		if n.Total > 0 {
			sent = fmt.Sprintf("%d of %d", n.Done, n.Total)
		}
		if !r.ReadAt.IsZero() {
			read = r.ReadAt.UTC().Format("2006-01-02 15:04 UTC")
		}
		rows = append(rows, []string{r.ID, dash(labels[r.ID]), state, sent, date(since), read})
	}
	if len(rows) == 1 {
		p.say("There are no runs.")
		return nil
	}
	return p.table(rows)
}

func (p program) resume(ctx context.Context, _ *config.Config, s *store.Store, _ []string) error {
	if err := worker.Resume(ctx, s); err != nil {
		return err
	}
	p.say("Sending goes on within a minute.")
	return nil
}

// ---- runs ----

// record is everything the database has about a person, for answering a
// request for a copy of the data.
type record struct {
	Exported      time.Time      `json:"exported_at"`
	Token         string         `json:"token_label,omitempty"`
	State         store.State    `json:"state"`
	DryRun        bool           `json:"dry_run"`
	Details       person.Details `json:"details"`
	US            bool           `json:"us_companies"`
	Authorization *signed        `json:"authorization,omitempty"`
	Created       *time.Time     `json:"created_at,omitempty"`
	Confirmed     *time.Time     `json:"email_confirmed_at,omitempty"`
	Started       *time.Time     `json:"started_at,omitempty"`
	Finished      *time.Time     `json:"finished_at,omitempty"`
	Requests      []request      `json:"requests"`
	Emails        string         `json:"emails"`
}

type signed struct {
	Text string    `json:"text"`
	Name string    `json:"signed_name"`
	At   time.Time `json:"signed_at"`
}

type request struct {
	Company string     `json:"company"`
	Website string     `json:"website,omitempty"`
	At      *time.Time `json:"contacted_at,omitempty"`
	Result  string     `json:"result"`
	URL     string     `json:"result_url,omitempty"`
}

func maybe(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func (p program) runExport(ctx context.Context, _ *config.Config, s *store.Store, args []string) error {
	id, err := one(args, "run ID")
	if err != nil {
		return err
	}
	r, err := s.Run(ctx, id)
	if err != nil {
		return missing(err, "run", id)
	}
	out := record{Exported: s.Now().UTC(), State: r.State, DryRun: r.DryRun, Details: r.Details, US: r.US, Created: maybe(r.CreatedAt), Confirmed: maybe(r.ConfirmedAt),
		Started: maybe(r.StartedAt), Finished: maybe(r.FinishedAt), Requests: []request{}, Emails: "The emails themselves are in the mailbox, under the label Expunge/" + r.Tag + "."}
	if !r.SignedAt.IsZero() {
		out.Authorization = &signed{r.Authorization, r.SignedName, r.SignedAt.UTC()}
	}
	tokens, err := s.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if t.RunID == id {
			out.Token = t.Label
		}
	}
	requests, err := s.Requests(ctx, id)
	if err != nil {
		return err
	}
	for _, q := range requests {
		e := request{Company: q.Name, Website: q.Website, At: maybe(q.FinishedAt), Result: "Not contacted yet", URL: q.ResultURL}
		if q.State != store.RequestPlanned && q.State != store.RequestSending {
			e.Result = results.Of(q).Title()
		}
		out.Requests = append(out.Requests, e)
	}
	enc := json.NewEncoder(p.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(out)
}

func (p program) runCancel(ctx context.Context, _ *config.Config, s *store.Store, args []string) error {
	id, err := one(args, "run ID")
	if err != nil {
		return err
	}
	if _, err := s.Run(ctx, id); err != nil {
		return missing(err, "run", id)
	}
	if err := s.Cancel(ctx, id); errors.Is(err, store.ErrState) {
		return errors.New("this run isn't queued, sending or waiting, so there is nothing to stop")
	} else if err != nil {
		return err
	}
	p.say("The run is cancelled. Nothing more is sent.")
	return nil
}

func (p program) runDelete(ctx context.Context, _ *config.Config, s *store.Store, args []string) error {
	id, err := one(args, "run ID")
	if err != nil {
		return err
	}
	r, err := s.Run(ctx, id)
	if err != nil {
		return missing(err, "run", id)
	}
	if r.Deleting || r.State == store.StateDeleted {
		return errors.New("this run is already deleted")
	}
	p.say("This stops run %s and deletes everything about the person: details, results, emails", id)
	p.say("and the token. It can't be undone. Type yes to go on:")
	answer, _ := bufio.NewReader(p.in).ReadString('\n')
	if strings.TrimSpace(strings.ToLower(answer)) != "yes" {
		return errors.New("nothing was deleted")
	}
	if err := s.Delete(ctx, id); err != nil {
		return err
	}
	p.say("Deleted. The emails in the mailbox follow within a few minutes. Copies in backups")
	p.say("stay until you replace the backups.")
	return nil
}

// ---- check ----

// check tests everything a real run needs without sending an email.
func (p program) check(ctx context.Context, c *config.Config) error {
	bad := 0
	result := func(what string, err error, good string) {
		if err != nil {
			bad++
			p.say("PROBLEM  %s: %v", what, err)
			return
		}
		p.say("ok       %s: %s", what, good)
	}
	mode := "real emails"
	if c.DryRun {
		mode = "dry run, nothing is sent"
	}
	result("Settings", nil, mode)
	for _, w := range c.Warnings {
		p.say("note     %s", w)
	}

	list, err := brokers.Load(c.BrokerList)
	if err != nil {
		return err
	}
	low, high := 0, 0
	for i, country := range person.Countries {
		n := len(worker.Select(c, list, country.Code, false))
		if i == 0 || n < low {
			low = n
		}
		high = max(high, n)
	}
	result("Companies", nil, fmt.Sprintf("%d to %d, depending on the country, without the US", low, high))

	w := worker.New(c, nil, list, nil)
	v, err := w.Delistd.Version(ctx)
	if err == nil && !strings.Contains(v, strings.TrimPrefix(brokers.Version(), "v")) {
		err = fmt.Errorf("version %s is installed, but Expunge was tested with %s", v, brokers.Version())
	}
	result("Delistd", err, v)

	if c.Mail.Password == "" {
		p.say("note     Mail account: not tested, because EXPUNGE_GMAIL_APP_PASSWORD isn't set")
	} else {
		result("Sending emails", w.SMTP.Check(ctx), fmt.Sprintf("the login at %s works", c.Mail.SMTPHost))
		box, err := w.Mailbox.Check(ctx)
		if err == nil && box.Trash == "" {
			err = errors.New("the login works, but the trash isn't visible over IMAP, so Expunge couldn't delete emails for good. In Gmail, open Settings, Labels and tick “Show in IMAP” for Trash")
		}
		result("Reading emails", err, fmt.Sprintf("the login at %s works", c.Mail.IMAPHost))
	}
	if bad > 0 {
		return fmt.Errorf("%d of the checks failed", bad)
	}
	return nil
}
