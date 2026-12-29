package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ricolehn/expunge/internal/delistd"
	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/store"
)

const (
	batchSize = 5
	emailGap  = 30 * time.Second

	pauseRefused = 24 * time.Hour // the mail provider doesn't want more
	pauseBroken  = time.Hour      // something is wrong here
	maxTries     = 3              // for one broker, if the server refuses only this email
	retryAfter   = 6 * time.Hour
	maxFailures  = 5 // different brokers in a row: it's not about them
)

// pace spreads the emails over the day. It is stored, so that a program that
// keeps restarting doesn't send faster.
type pace struct {
	Next  time.Time `json:"next"`  // no email before this
	Begun time.Time `json:"begun"` // the current batch
	Left  int       `json:"left"`  // emails left in it
	Last  string    `json:"last"`  // the run that had the last email
}

const (
	metaPace        = "pace"
	metaPausedUntil = "paused_until"
	metaPausedWhy   = "paused_why"
	metaFailures    = "failures_in_a_row"
)

// Paused returns until when sending is paused and why, or the zero time.
func Paused(ctx context.Context, s *store.Store) (until time.Time, why string, err error) {
	if until, err = s.MetaTime(ctx, metaPausedUntil); err != nil || !s.Now().Before(until) {
		return time.Time{}, "", err
	}
	why, err = s.Meta(ctx, metaPausedWhy)
	return until, why, err
}

// Resume ends a pause.
func Resume(ctx context.Context, s *store.Store) error {
	return errors.Join(s.SetMeta(ctx, metaPausedUntil, ""), s.SetMeta(ctx, metaPausedWhy, ""), s.SetMeta(ctx, metaFailures, ""))
}

func (w *Worker) pause(ctx context.Context, d time.Duration, why string) error {
	until := w.now().Add(d)
	w.Log.Error("sending is paused", "until", until.Format(time.RFC3339), "why", why)
	w.tellAdmin(ctx, "paused", "sending is paused",
		fmt.Sprintf("Expunge has stopped sending requests until %s. The reason: %s.", mail.Moment(until), why),
		"It continues by itself after that. Nothing gets lost, and no company is contacted twice.",
		"If you have fixed the cause, you can continue earlier with “Continue now” on the dashboard.")
	return errors.Join(w.Store.SetMeta(ctx, metaPausedWhy, why), w.Store.SetMetaTime(ctx, metaPausedUntil, until))
}

// interval is the time from one batch to the next.
func (w *Worker) interval(total, active int) time.Duration {
	perDay := min(total, w.Config.DailyPerUser*active)
	return 24 * time.Hour * time.Duration(min(batchSize, perDay)) / time.Duration(perDay)
}

// send sends at most one email, if it is time for one.
func (w *Worker) send(ctx context.Context) (time.Time, error) {
	if w.Config.DryRun {
		return time.Time{}, nil
	}
	runs, err := w.Store.Runs(ctx, store.StateSending)
	if err != nil {
		return time.Time{}, err
	}
	runs = slices.DeleteFunc(runs, func(r *store.Run) bool { return r.DryRun })
	maps.DeleteFunc(w.failures, func(job string, _ *failures) bool { // of runs that are over
		id, ok := strings.CutPrefix(job, preparing)
		return ok && !slices.ContainsFunc(runs, func(r *store.Run) bool { return r.ID == id })
	})
	until, _, err := Paused(ctx, w.Store)
	if err != nil || !until.IsZero() || len(runs) == 0 {
		return until, err
	}

	// First everything that can go wrong without an email being involved. If
	// one run can't be prepared, the others go on.
	opened, again := map[string]*delistd.Run{}, w.now().Add(time.Hour)
	for _, r := range runs {
		job := preparing + r.ID
		if f := w.failures[job]; f == nil || !w.now().Before(f.retry) {
			d, err := w.open(ctx, r)
			if err == nil {
				opened[r.ID] = d
				delete(w.failures, job)
				continue
			}
			if ctx.Err() != nil {
				return time.Time{}, err
			}
			w.failed(ctx, job, err)
		}
		again = earlier(again, w.failures[job].retry)
	}

	p, err := w.pace(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if w.now().Before(p.Next) {
		return earlier(again, p.Next), nil
	}

	first, err := w.Store.MetaTime(ctx, store.MetaFirstRequest)
	if err != nil {
		return time.Time{}, err
	}
	total := w.Config.Quota(first).Total(w.now())

	// Take turns: begin with whoever comes after the last one.
	for i, r := range runs {
		if r.ID == p.Last {
			runs = append(runs[i+1:len(runs):len(runs)], runs[:i+1]...)
			break
		}
	}
	for _, r := range runs {
		d := opened[r.ID]
		if d == nil {
			continue
		}
		q, err := w.Store.Claim(ctx, r.ID, store.Limits{PerPerson: w.Config.DailyPerUser, Total: total})
		switch {
		case errors.Is(err, store.ErrNothingDue):
			done, err := w.Store.FinishSending(ctx, r.ID)
			if err != nil {
				return time.Time{}, err
			}
			if done {
				w.Log.Info("all requests of a run are sent", "run", r.ID)
				return w.now(), nil // the slot is free
			}
			continue
		case errors.Is(err, store.ErrPersonLimit), errors.Is(err, store.ErrState):
			continue
		case errors.Is(err, store.ErrTotalLimit):
			return w.now().Add(time.Minute), nil
		case err != nil:
			return time.Time{}, err
		}

		if p.Left <= 0 {
			p.Left, p.Begun = min(batchSize, total), w.now()
		}
		p.Left--
		p.Last = r.ID
		// From here on nothing may be cut short: the email goes out and its
		// outcome is written down, even if the program is being stopped.
		sending := context.WithoutCancel(ctx)
		wait := func(until time.Time) error {
			p.Next = later(w.now().Add(emailGap), until)
			if p.Left == 0 {
				p.Next = later(p.Next, p.Begun.Add(w.interval(total, len(runs))))
			}
			return w.setPace(sending, p)
		}
		// First without knowing the outcome, or a program that crashes again
		// and again would send without a pause.
		if err := wait(time.Time{}); err != nil {
			return time.Time{}, errors.Join(err, w.Store.Settle(sending, r.ID, q.BrokerID, store.Outcome{State: store.RequestPlanned, Records: q.Records, Untouched: true}))
		}
		until, err := w.attempt(sending, d, r, q)
		if err := errors.Join(err, wait(until)); err != nil {
			return time.Time{}, err
		}
		// The last email frees the slot at once.
		if done, err := w.Store.FinishSending(sending, r.ID); err != nil || done {
			w.Log.Info("all requests of a run are sent", "run", r.ID)
			return w.now(), err
		}
		return earlier(again, p.Next), nil
	}
	return w.now().Add(time.Minute), nil // nobody's turn: they have reached a limit or can't be prepared
}

// preparing and the run are a job of their own, so that one run that doesn't
// work is noticed while the others go on.
const preparing = "preparing the requests for run "

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (w *Worker) pace(ctx context.Context) (pace, error) {
	var p pace
	v, err := w.Store.Meta(ctx, metaPace)
	if err == nil && v != "" {
		err = json.Unmarshal([]byte(v), &p)
	}
	return p, err
}

func (w *Worker) setPace(ctx context.Context, p pace) error {
	doc, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return w.Store.SetMeta(ctx, metaPace, string(doc))
}

// attempt sends one claimed request and records what became of it. The result
// is the time before which nothing else should be sent.
func (w *Worker) attempt(ctx context.Context, d *delistd.Run, r *store.Run, q *store.Request) (time.Time, error) {
	err := d.Send(ctx, q.BrokerID, q.Records > 0)
	if errors.Is(err, delistd.ErrNotStarted) {
		return time.Time{}, errors.Join(err, w.Store.Settle(ctx, r.ID, q.BrokerID, store.Outcome{State: store.RequestPlanned, Records: q.Records, Untouched: true}))
	}
	// Otherwise the command's result says little: it also ends well if the
	// email was refused, and it can fail after the email went out. Only its
	// record counts.
	return w.settle(ctx, d, r, q, err, false)
}

// settle reads what Delistd recorded about the newest attempt. stopped means
// that this program was interrupted during it.
func (w *Worker) settle(ctx context.Context, d *delistd.Run, r *store.Run, q *store.Request, failed error, stopped bool) (time.Time, error) {
	var records []delistd.Request
	rep, err := d.Export(ctx)
	if err == nil {
		records = rep.Broker(q.BrokerID).Requests
	}
	save := func(o store.Outcome) error {
		o.Records = max(len(records), q.Records)
		return w.Store.Settle(ctx, r.ID, q.BrokerID, o)
	}
	log := w.Log.With("run", r.ID, "broker", q.BrokerID)

	// Delistd writes its record after the email. So if there is none, the
	// email may still have gone out, and the broker must not get another one.
	if len(records) <= q.Records {
		log.Warn("nobody knows whether this request went out, so it is not sent again", "error", errors.Join(failed, err))
		saved := save(store.Outcome{State: store.RequestUnconfirmed})
		if stopped {
			return time.Time{}, saved
		}
		return time.Time{}, errors.Join(saved, w.pause(ctx, pauseBroken, "Delistd didn't say what happened to a request"))
	}
	last := records[0]
	for _, rec := range records[1:] {
		if !rec.SentAt.Before(last.SentAt) {
			last = rec
		}
	}

	switch {
	case last.Status == delistd.StatusSent:
		w.unsent = 0
		return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestSent, MessageID: last.MessageID}), w.Store.SetMeta(ctx, metaFailures, ""))
	case !last.Failed():
		log.Warn("the mail server didn't confirm this request, so it is not sent again")
		return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestUnconfirmed, MessageID: last.MessageID}), w.countFailure(ctx, q.BrokerID))
	case last.LimitReached():
		return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestPlanned, Untouched: true}), w.pause(ctx, pauseRefused, "the mail provider says that the sending limit is reached"))
	case last.RecipientRefused():
		log.Info("the mail server doesn't accept this company's address")
		return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestFailed}), w.countFailure(ctx, q.BrokerID))
	}

	// Delistd has one text for everything else, from a cable that isn't
	// plugged in to a refused letter. So find out what still works.
	switch err := w.SMTP.Check(ctx); {
	case errors.Is(err, mail.ErrLogin):
		return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestPlanned, Untouched: true}), w.pause(ctx, pauseRefused, "the mail provider refuses the login"))
	case err != nil:
		w.unsent++
		wait := min(time.Duration(1<<min(w.unsent-1, 6))*time.Minute, time.Hour)
		log.Warn("can't reach the mail server", "error", err, "again_in", wait)
		if w.unsent == 6 { // after about half an hour
			w.tellAdmin(ctx, "offline", "the mail server can't be reached",
				fmt.Sprintf("Expunge can't connect to %s to send requests. It keeps trying.", w.Config.Mail.SMTPHost), fmt.Sprintf("The last error was: %v", err))
		}
		return w.now().Add(wait), save(store.Outcome{State: store.RequestPlanned, Untouched: true})
	case q.Tries >= maxTries:
		log.Warn("the mail server refused this request for the last time")
		return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestFailed}), w.countFailure(ctx, q.BrokerID))
	}
	log.Warn("the mail server refused this request", "try", q.Tries)
	return time.Time{}, errors.Join(save(store.Outcome{State: store.RequestPlanned, RetryAt: w.now().Add(retryAfter)}), w.countFailure(ctx, q.BrokerID))
}

// countFailure pauses if the requests to several different companies fail one
// after the other. Then it isn't about the companies, and going on would only
// make it worse. After the pause, one more failure is enough to pause again.
func (w *Worker) countFailure(ctx context.Context, broker string) error {
	v, err := w.Store.Meta(ctx, metaFailures)
	if err != nil {
		return err
	}
	failed := strings.Fields(v)
	if !slices.Contains(failed, broker) {
		failed = append(failed, broker)
	}
	if err := w.Store.SetMeta(ctx, metaFailures, strings.Join(failed, " ")); err != nil {
		return err
	}
	if len(failed) >= maxFailures {
		return w.pause(ctx, pauseRefused, "the mail provider refused several requests in a row")
	}
	return nil
}

// recover finds out what became of a request that was on its way when the
// program stopped.
func (w *Worker) recover(ctx context.Context) (time.Time, error) {
	left, err := w.Store.InFlight(ctx)
	if err != nil {
		return time.Time{}, err
	}
	for _, q := range left {
		r, err := w.Store.Run(ctx, q.RunID)
		if err != nil {
			return time.Time{}, err
		}
		if _, err := w.settle(ctx, w.Delistd.Open(w.Config.RunDir(r.ID)), r, &q, nil, true); err != nil {
			return time.Time{}, err
		}
	}
	return time.Time{}, nil
}
