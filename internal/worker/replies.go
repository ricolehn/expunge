package worker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/ricolehn/expunge/internal/delistd"
	"github.com/ricolehn/expunge/internal/results"
	"github.com/ricolehn/expunge/internal/store"
)

const (
	readEvery    = time.Hour
	maxLinkTries = 3
	metaReadAt   = "replies_at"
)

// LastRead says when the mailbox was last read.
func LastRead(ctx context.Context, s *store.Store) (time.Time, error) {
	return s.MetaTime(ctx, metaReadAt)
}

// replies files the new mail by person, lets Delistd read it, opens
// confirmation links and ends the runs that are due.
func (w *Worker) replies(ctx context.Context) (time.Time, error) {
	if w.Config.DryRun {
		return time.Time{}, nil
	}
	last, err := w.Store.MetaTime(ctx, metaReadAt)
	if err != nil || w.now().Before(last.Add(readEvery)) {
		return last.Add(readEvery), err
	}
	now := w.now()
	if err := w.sort(ctx); err != nil {
		return time.Time{}, err
	}
	runs, err := w.Store.Runs(ctx, store.StateSending, store.StateWaiting)
	if err != nil {
		return time.Time{}, err
	}
	var errs []error
	for _, r := range runs {
		if r.DryRun {
			continue
		}
		if err := w.read(ctx, r); err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", r.ID, err)) // the others go on
		}
	}
	if err := errors.Join(errs...); err != nil {
		return time.Time{}, err
	}
	return now.Add(readEvery), w.Store.SetMetaTime(ctx, metaReadAt, now)
}

// sort files the new mail by person.
func (w *Worker) sort(ctx context.Context) error {
	dir, err := w.Store.Directory(ctx, func(id string) []string {
		b, _ := w.Brokers.Broker(id)
		return b.Senders()
	})
	if err != nil {
		return err
	}
	return w.Mailbox.Sort(ctx, w.Store, dir, func(run string) error { return w.Store.MarkUnread(ctx, run) })
}

// read brings the results of one run up to date.
func (w *Worker) read(ctx context.Context, r *store.Run) error {
	requests, err := w.Store.Requests(ctx, r.ID)
	if err != nil {
		return err
	}
	if !r.Unread && !slices.ContainsFunc(requests, func(q store.Request) bool { return q.LinkState == store.LinkNew }) {
		return w.finish(ctx, r) // nothing new
	}
	d, err := w.open(ctx, r)
	if err != nil {
		return err
	}
	if r.Unread {
		began := w.now()
		since := r.ReadAt
		if since.IsZero() {
			since = r.StartedAt
		}
		// two more days, because mail can arrive with an older date
		days := int(math.Ceil(began.Sub(since).Hours()/24)) + 2
		if err := d.Monitor(ctx, days, hidden(requests)); err != nil {
			return err
		}
		if err := w.Store.MarkRead(ctx, r.ID, began); err != nil {
			return err
		}
	}

	rep, err := d.Export(ctx)
	if err != nil {
		return err
	}
	answer, together := answers(rep, requests, r.Tag)
	opened := false
	for _, q := range requests {
		url := results.Link(answer[q.BrokerID])
		if url == "" || q.State == store.RequestPlanned {
			continue
		}
		if url != q.LinkURL {
			if err := w.Store.NewLink(ctx, r.ID, q.BrokerID, url); err != nil {
				return err
			}
			q.LinkState, q.LinkTries = store.LinkNew, 0
		}
		if q.LinkState != store.LinkNew {
			continue
		}
		state := store.LinkFailed // Delistd could open somebody else's link, so the person gets this one
		if !together[q.BrokerID] {
			if state, err = w.openLink(ctx, d, q); err != nil {
				return err
			}
		}
		if err := w.Store.LinkTried(ctx, r.ID, q.BrokerID, state); err != nil {
			return err
		}
		opened = true
	}
	if opened {
		if requests, err = w.Store.Requests(ctx, r.ID); err != nil {
			return err
		}
	}

	var changed []store.Reply
	for i := range requests {
		q := &requests[i]
		if q.State == store.RequestPlanned || q.State == store.RequestSending {
			continue
		}
		v := results.Judge(*q, answer[q.BrokerID])
		if q.Result != string(v.Group) || q.ResultURL != v.URL {
			q.Result, q.ResultURL = string(v.Group), v.URL
			changed = append(changed, store.Reply{BrokerID: q.BrokerID, Result: q.Result, ResultURL: q.ResultURL})
		}
	}
	if err := w.Store.SaveReplies(ctx, r.ID, changed); err != nil {
		return err
	}
	return w.finish(ctx, r)
}

// openLink lets Delistd open a broker's confirmation link. A page that doesn't
// say whether it worked usually wants a click, so after three tries the broker
// counts as skipped.
func (w *Worker) openLink(ctx context.Context, d *delistd.Run, q store.Request) (store.LinkState, error) {
	failed := d.Confirm(ctx, q.BrokerID)
	if ctx.Err() != nil {
		return q.LinkState, ctx.Err()
	}
	rep, err := d.Export(ctx)
	if err != nil {
		return q.LinkState, err
	}
	switch status := rep.Broker(q.BrokerID).PipelineStatus; {
	case failed == nil && status == delistd.LinkAccepted:
		return store.LinkAccepted, nil
	case status == delistd.LinkFailed, q.LinkTries+1 >= maxLinkTries:
		return store.LinkFailed, nil
	}
	return store.LinkNew, nil
}

// finish ends a run if its time is up or nothing can change any more.
func (w *Worker) finish(ctx context.Context, r *store.Run) error {
	if r.State != store.StateWaiting {
		return nil
	}
	requests, err := w.Store.Requests(ctx, r.ID)
	if err != nil {
		return err
	}
	if r.DryRun {
		requests = results.Pretend(requests, w.Config.URL("example"))
	}
	s := results.Summarize(requests)
	if !r.DryRun && !s.Settled && w.now().Before(r.SentAt.Add(w.Config.ReplyWait)) {
		return nil
	}
	writer, err := Writer(ctx, w.Config, w.Store)
	if err != nil {
		return err
	}
	err = w.Store.Complete(ctx, r.ID, s.Totals(), func(r *store.Run, _ string) store.Message { return writer.Summary(r, s) })
	if errors.Is(err, store.ErrState) { // cancelled or deleted a moment ago
		return nil
	}
	if err == nil {
		w.Log.Info("run complete", "run", r.ID, "contacted", s.All.Total)
	}
	return err
}
