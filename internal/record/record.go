// Package record puts together everything the database has about a person, for
// answering a request for a copy of the data.
package record

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/ricolehn/expunge/internal/person"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

// Record is everything about one run.
type Record struct {
	Exported      time.Time      `json:"exported_at"`
	Label         string         `json:"link_label,omitempty"`
	State         store.State    `json:"state"`
	DryRun        bool           `json:"dry_run"`
	Details       person.Details `json:"details"`
	US            bool           `json:"us_companies"`
	Authorization *Signed        `json:"authorization,omitempty"`
	Created       *time.Time     `json:"created_at,omitempty"`
	Confirmed     *time.Time     `json:"email_confirmed_at,omitempty"`
	Started       *time.Time     `json:"started_at,omitempty"`
	Finished      *time.Time     `json:"finished_at,omitempty"`
	Requests      []Request      `json:"requests"`
	Emails        string         `json:"emails"`
}

// Signed is the authorization.
type Signed struct {
	Text string    `json:"text"`
	Name string    `json:"signed_name"`
	At   time.Time `json:"signed_at"`
}

// Request is what is known about one company.
type Request struct {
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

// Of reads the record of a run.
func Of(ctx context.Context, s *store.Store, run string) (*Record, error) {
	r, err := s.Run(ctx, run)
	if err != nil {
		return nil, err
	}
	out := &Record{Exported: s.Now().UTC(), State: r.State, DryRun: r.DryRun, Details: r.Details, US: r.US, Created: maybe(r.CreatedAt), Confirmed: maybe(r.ConfirmedAt),
		Started: maybe(r.StartedAt), Finished: maybe(r.FinishedAt), Requests: []Request{}, Emails: "The emails themselves are in the mailbox, under the label Expunge/" + r.Tag + "."}
	if !r.SignedAt.IsZero() {
		out.Authorization = &Signed{r.Authorization, r.SignedName, r.SignedAt.UTC()}
	}
	tokens, err := s.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range tokens {
		if t.RunID == run {
			out.Label = t.Label
		}
	}
	requests, err := s.Requests(ctx, run)
	if err != nil {
		return nil, err
	}
	for _, q := range requests {
		e := Request{Company: q.Name, Website: q.Website, At: maybe(q.FinishedAt), Result: "Not contacted yet", URL: q.ResultURL}
		switch {
		case r.DryRun:
			e.At, e.Result = nil, "Not contacted, because this is a test run"
		case q.State != store.RequestPlanned && q.State != store.RequestSending:
			e.Result = results.Of(q).Title()
		}
		out.Requests = append(out.Requests, e)
	}
	return out, nil
}

// Write prints the record as JSON.
func (r *Record) Write(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}
