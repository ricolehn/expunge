package worker

import (
	"context"
	"errors"
	"time"

	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/store"
)

// SendMail sends the next of Expunge's own emails, if one is due, and returns
// when to look again.
func (w *Worker) SendMail(ctx context.Context) time.Time {
	const idle = 10 * time.Second
	if w.Config.DryRun {
		return w.now().Add(idle)
	}
	w.mailing.Lock()
	defer w.mailing.Unlock()
	m, err := w.Store.DueMail(ctx)
	if errors.Is(err, store.ErrNotFound) || ctx.Err() != nil {
		return w.now().Add(idle)
	}
	if err == nil {
		err = w.Store.MailTrying(ctx, m.ID)
	}
	if err != nil {
		w.Log.Error("can't read the outbox", "error", err)
		return w.now().Add(time.Minute)
	}
	ctx = context.WithoutCancel(ctx) // finish what has begun
	log := w.Log.With("kind", m.Kind, "run", m.RunID)
	switch err = w.SMTP.Send(ctx, m); {
	case err == nil:
		err = w.Store.MailSent(ctx, m.ID)
	case errors.Is(err, mail.ErrRefused), w.now().Sub(m.CreatedAt) > patience(m.Kind):
		log.Error("an email to a user or the admin could not be sent", "error", err)
		err = w.Store.MailFailed(ctx, m.ID, time.Time{})
	default:
		wait := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}[min(m.Tries, 3)]
		log.Warn("an email has to wait", "error", err, "again_in", wait)
		err = w.Store.MailFailed(ctx, m.ID, w.now().Add(wait))
	}
	if err != nil {
		w.Log.Error("can't update the outbox", "error", err)
		return w.now().Add(time.Minute)
	}
	return w.now()
}

// patience is how long an email is worth sending.
func patience(kind string) time.Duration {
	if kind == store.KindConfirm {
		return 48 * time.Hour // the link has expired by then
	}
	return 7 * 24 * time.Hour
}
