// Package worker does everything that happens without the person: it moves the
// queue on, sends the requests in small batches, reads the answers every hour,
// opens confirmation links, finishes runs and deletes data.
//
// One goroutine does all of this, one thing after another, so two Delistd
// programs never run at the same time. Only Expunge's own emails go out
// separately, because a confirmation link shouldn't have to wait.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/delistd"
	"github.com/ricolehn/expunge/internal/letter"
	"github.com/ricolehn/expunge/internal/mail"
	"github.com/ricolehn/expunge/internal/mailbox"
	"github.com/ricolehn/expunge/internal/store"
)

// Worker needs all of its exported fields.
type Worker struct {
	Config  *config.Config
	Store   *store.Store
	Brokers *brokers.List
	Delistd *delistd.Program
	Mailbox *mailbox.Account
	SMTP    *mail.Sender
	Log     *slog.Logger

	wake     chan struct{}
	wakeMail chan struct{}
	wakeTest chan struct{}
	once     sync.Once

	ready    map[string]bool      // runs whose Delistd files were written by this process
	failures map[string]*failures // jobs that don't work at the moment
	trouble  *string              // what the dashboard says about them, nil before the first time
	unsent   int                  // attempts in a row without reaching the mail server

	mailing sync.Mutex // held while one of Expunge's own emails goes out
}

type failures struct {
	count int
	retry time.Time
	last  error
}

// New connects the parts the way the settings say.
func New(c *config.Config, s *store.Store, list *brokers.List, log *slog.Logger) *Worker {
	m := c.Mail
	return &Worker{Config: c, Store: s, Brokers: list, Log: log,
		Delistd: &delistd.Program{Path: c.Delistd, Home: c.DelistdHome(), MachineID: c.MachineID()},
		Mailbox: &mailbox.Account{Host: m.IMAPHost, Port: m.IMAPPort, Login: m.Address, Password: m.Password},
		SMTP:    &mail.Sender{Host: m.SMTPHost, Port: m.SMTPPort, Login: m.Address, Password: m.Password, ReplyTo: c.AdminEmail, Domain: c.BaseURL.Hostname()},
	}
}

func (w *Worker) init() {
	w.once.Do(func() {
		w.wake, w.wakeMail, w.wakeTest = make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1)
		w.ready, w.failures = map[string]bool{}, map[string]*failures{}
	})
}

func (w *Worker) now() time.Time { return w.Store.Now() }

// Writer composes emails and texts with the dates that apply now.
func Writer(ctx context.Context, c *config.Config, s *store.Store) (mail.Writer, error) {
	first, err := s.MetaTime(ctx, store.MetaFirstRequest)
	return mail.NewWriter(first, c, s.Now()), err
}

// Wake makes the worker look for something to do now, for example after
// somebody signed or deleted everything.
func (w *Worker) Wake() {
	w.init()
	for _, c := range []chan struct{}{w.wake, w.wakeMail} {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// Run works until ctx ends. An email that is on its way out is finished first.
func (w *Worker) Run(ctx context.Context) {
	w.init()
	var wg sync.WaitGroup
	wg.Go(func() { w.loop(ctx, w.wakeMail, w.SendMail) })
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.wakeTest:
				w.testMail(ctx)
			}
		}
	})
	w.loop(ctx, w.wake, func(ctx context.Context) time.Time {
		next := w.Step(ctx)
		select { // whatever just happened may have written an email
		case w.wakeMail <- struct{}{}:
		default:
		}
		return next
	})
	wg.Wait()
}

// longestWait is how long it takes at most until the worker notices what a
// command of the operator changed in the database.
const longestWait = 30 * time.Second

func (w *Worker) loop(ctx context.Context, wake <-chan struct{}, step func(context.Context) time.Time) {
	for ctx.Err() == nil {
		next := step(ctx)
		wait := time.NewTimer(min(longestWait, max(20*time.Millisecond, next.Sub(w.now()))))
		select {
		case <-ctx.Done():
		case <-wake:
		case <-wait.C:
		}
		wait.Stop()
	}
}

const (
	retryJob    = 10 * time.Minute
	tellAdminAt = 3 // failures in a row, about half an hour
)

// Step does whatever is due and returns when there will be more to do. It
// sends at most one email to a broker.
func (w *Worker) Step(ctx context.Context) time.Time {
	w.init()
	next := w.now().Add(time.Hour)
	for _, job := range []struct {
		name string
		do   func(context.Context) (time.Time, error)
	}{
		{"looking after a request that was interrupted", w.recover},
		{"deleting a person's data", w.remove},
		{"moving the queue on", w.queue},
		{"doing a test run", w.rehearse},
		{"reading the answers", w.replies},
		{"sending requests", w.send},
		{"cleaning up", w.tidy},
	} {
		if ctx.Err() != nil {
			break
		}
		if f := w.failures[job.name]; f != nil && w.now().Before(f.retry) {
			next = earlier(next, f.retry)
			continue
		}
		at, err := job.do(ctx)
		if err != nil && ctx.Err() == nil {
			at = w.failed(ctx, job.name, err)
		} else {
			delete(w.failures, job.name)
		}
		if !at.IsZero() {
			next = earlier(next, at)
		}
	}
	w.report(ctx)
	return next
}

const metaTrouble = "trouble"

// Trouble says what doesn't work at the moment, one thing in each line.
func Trouble(ctx context.Context, s *store.Store) ([]string, error) {
	v, err := s.Meta(ctx, metaTrouble)
	return strings.FieldsFunc(v, func(r rune) bool { return r == '\n' }), err
}

// report keeps the dashboard up to date.
func (w *Worker) report(ctx context.Context) {
	var lines []string
	for _, job := range slices.Sorted(maps.Keys(w.failures)) {
		lines = append(lines, job+": "+strings.Join(strings.Fields(w.failures[job].last.Error()), " "))
	}
	text := strings.Join(lines, "\n")
	if ctx.Err() != nil || w.trouble != nil && *w.trouble == text {
		return
	}
	if err := w.Store.SetMeta(ctx, metaTrouble, text); err != nil {
		w.Log.Error("can't store what doesn't work", "error", err)
		return
	}
	w.trouble = &text
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// failed notes a job that didn't work and returns when to try again. The texts
// of errors never contain anything about a person.
func (w *Worker) failed(ctx context.Context, job string, err error) time.Time {
	f := w.failures[job]
	if f == nil {
		f = &failures{}
		w.failures[job] = f
	}
	f.count++
	f.last, f.retry = err, w.now().Add(retryJob)
	w.Log.Error("failed, trying again in 10 minutes", "job", job, "error", err)
	if f.count >= tellAdminAt || errors.Is(err, mailbox.ErrLogin) {
		// One email a day about everything, because one cause usually stops
		// several jobs.
		w.tellAdmin(ctx, "failing", "something doesn't work",
			fmt.Sprintf("This doesn't work at the moment: %s.", strings.Join(slices.Sorted(maps.Keys(w.failures)), "; ")),
			fmt.Sprintf("The last error was: %v", err),
			"Expunge keeps trying every 10 minutes. The dashboard tells you when it works again.")
	}
	return f.retry
}

func (w *Worker) tellAdmin(ctx context.Context, topic, subject string, paragraphs ...string) {
	if w.Config.DryRun {
		return // nothing is sent, and it would be old news when that changes
	}
	message := mail.Writer{Config: w.Config}.Admin(subject, paragraphs...)
	if err := w.Store.NotifyAdmin(ctx, w.Config.AdminEmail, topic, message); err != nil {
		w.Log.Error("can't store an email to the admin", "error", err)
	}
}

// Plan returns the companies a run contacts, in random order so that several
// people don't write to the same company at the same time. US companies come
// last.
func (w *Worker) plan(r *store.Run) []brokers.Broker {
	list := Select(w.Config, w.Brokers, r.Details.Country, r.US)
	us := slices.IndexFunc(list, brokers.Broker.US)
	if us < 0 {
		us = len(list)
	}
	for _, part := range [][]brokers.Broker{list[:us], list[us:]} {
		rand.Shuffle(len(part), func(i, j int) { part[i], part[j] = part[j], part[i] })
	}
	return list
}

// Select returns the companies for somebody in a country.
func Select(c *config.Config, list *brokers.List, country string, us bool) []brokers.Broker {
	return list.Select(brokers.Choice{Country: country, Regions: c.BrokerRegions, US: us, ExcludedCategories: c.ExcludedCategories})
}

// queue starts whoever is next, and tells the others that they have to wait.
func (w *Worker) queue(ctx context.Context) (time.Time, error) {
	writer, err := Writer(ctx, w.Config, w.Store)
	if err != nil {
		return time.Time{}, err
	}
	for {
		r, err := w.Store.Promote(ctx, w.Config.MaxActive, w.Config.DryRun, w.plan, func(r *store.Run, _ string) store.Message {
			total, us := 0, 0
			for _, b := range Select(w.Config, w.Brokers, r.Details.Country, r.US) {
				total++
				if b.US() {
					us++
				}
			}
			return writer.Started(r, total, us)
		})
		if err != nil {
			return time.Time{}, err
		}
		if r == nil {
			break
		}
		w.Log.Info("run started", "run", r.ID, "dry_run", r.DryRun)
	}
	return time.Time{}, w.Store.NotifyQueued(ctx, writer.Queued)
}

// limitMargin keeps Delistd's own daily limit a little above ours. It only has
// to catch a mistake in our counting: Delistd counts from the moment an email
// is out, a few seconds later than we do, and says nothing when it stops.
var limitMargin = 20

// open returns a run's Delistd directory. The files are written again by every
// new process, because the password or another setting may have changed.
func (w *Worker) open(ctx context.Context, r *store.Run) (*delistd.Run, error) {
	d := w.Delistd.Open(w.Config.RunDir(r.ID))
	if w.ready[r.ID] && d.Ready() {
		return d, nil
	}
	m := w.Config.Mail
	folder := "Expunge/" + r.Tag
	if r.DryRun {
		m.Password = "not-used-in-a-dry-run" // Delistd wants one even if it doesn't send
	} else {
		var err error
		if folder, err = w.Mailbox.Folder(ctx, r.Tag); err != nil {
			return nil, err
		}
	}
	requests, err := w.Store.Requests(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	var list []brokers.Broker
	var gone []string
	for _, q := range requests {
		if b, ok := w.Brokers.Broker(q.BrokerID); ok {
			list = append(list, b)
		} else if !d.Ready() {
			// The list was updated between the start of this run and now.
			if err := w.Store.DropPlanned(ctx, r.ID, q.BrokerID); err != nil {
				return nil, err
			}
			gone = append(gone, q.BrokerID)
		}
	}
	requests = slices.DeleteFunc(requests, func(q store.Request) bool { return slices.Contains(gone, q.BrokerID) })
	p := r.Details
	err = d.Write(delistd.Setup{
		Person: delistd.Person{
			FirstName: p.FirstName, LastName: p.LastName, NameVariants: p.PreviousNames, Emails: p.Emails(), Phone: p.Phone,
			Address: p.Street, City: p.City, State: p.State, PostalCode: p.PostalCode, Country: p.Country,
			PreviousAddresses: p.PreviousAddresses, DateOfBirth: p.BirthDate,
		},
		Mailbox: delistd.Mailbox{
			Login: m.Address, Password: m.Password, SMTPHost: m.SMTPHost, SMTPPort: m.SMTPPort,
			IMAPHost: m.IMAPHost, IMAPPort: m.IMAPPort, AuthServerID: m.AuthServerID,
		},
		ReplyTo: m.PlusAddress(r.Tag), Folder: folder, DailyLimit: w.Config.DailyPerUser + limitMargin, Brokers: list,
		Letter: letter.Letter{Country: p.Country, Tag: r.Tag, SignedAt: r.SignedAt, Marks: marks(requests)}.Template(),
	})
	if err != nil {
		return nil, err
	}
	w.ready[r.ID] = true
	return d, nil
}

// rehearse does a dry run: Delistd writes every letter but sends nothing.
func (w *Worker) rehearse(ctx context.Context) (time.Time, error) {
	runs, err := w.Store.Runs(ctx, store.StateSending, store.StateWaiting)
	if err != nil {
		return time.Time{}, err
	}
	var again time.Time
	for _, r := range runs {
		if !r.DryRun {
			continue
		}
		if r.State == store.StateSending {
			d, err := w.open(ctx, r)
			if err != nil {
				return again, err
			}
			requests, err := w.Store.Requests(ctx, r.ID)
			if err != nil {
				return again, err
			}
			var ids []string
			for _, q := range requests {
				if q.State == store.RequestPlanned && len(ids) < 50 {
					ids = append(ids, q.BrokerID)
				}
			}
			if len(ids) > 0 {
				if err := d.Preview(ctx, ids); err != nil {
					return again, err
				}
				err := w.Store.SimulateSending(ctx, r.ID, ids)
				if errors.Is(err, store.ErrState) {
					continue // cancelled, deleted or started for real a moment ago
				}
				if err != nil {
					return again, err
				}
			}
			if done, err := w.Store.FinishSending(ctx, r.ID); err != nil || !done {
				again = w.now() // the next part, after whatever else is due
				if err != nil {
					return again, err
				}
				continue
			}
			if r, err = w.Store.Run(ctx, r.ID); err != nil {
				return again, err
			}
		}
		if err := w.finish(ctx, r); err != nil {
			return again, err
		}
		again = w.now() // the slot is free
	}
	return again, nil
}

// tidy removes what nobody needs any more.
func (w *Worker) tidy(ctx context.Context) (time.Time, error) {
	const every = time.Hour
	last, err := w.Store.MetaTime(ctx, "tidy_at")
	if err != nil || w.now().Before(last.Add(every)) {
		return last.Add(every), err
	}
	if err := w.Store.Tidy(ctx); err != nil {
		return time.Time{}, err
	}
	if !w.Config.DryRun {
		// Answers that couldn't be assigned are kept as long as the longest
		// data of anyone they could be about.
		if err := w.Mailbox.Clean(ctx, w.now().Add(-w.Config.ReplyWait-w.Config.DeleteAfter)); err != nil {
			return time.Time{}, err
		}
	}
	return w.now().Add(every), w.Store.SetMetaTime(ctx, "tidy_at", w.now())
}

// remove deletes data that has been kept long enough or that somebody wants
// gone now.
func (w *Worker) remove(ctx context.Context) (time.Time, error) {
	old, err := w.Store.Expired(ctx, w.Config.DeleteAfter)
	if err != nil {
		return time.Time{}, err
	}
	for _, id := range old {
		if err := w.Store.Expire(ctx, id); err != nil && !errors.Is(err, store.ErrState) {
			return time.Time{}, err
		}
	}
	purges, err := w.Store.Purges(ctx)
	if err != nil || len(purges) == 0 {
		return time.Time{}, err
	}
	// An email to this person may be on its way out right now. Its copy has to
	// be in the mailbox before the search.
	w.mailing.Lock()
	w.mailing.Unlock()
	var errs []error
	for _, p := range purges {
		errs = append(errs, w.purge(ctx, p))
	}
	return time.Time{}, errors.Join(errs...)
}

func (w *Worker) purge(ctx context.Context, p store.Purge) error {
	delete(w.ready, p.RunID)
	if err := w.Delistd.Open(w.Config.RunDir(p.RunID)).Remove(); err != nil {
		return err
	}
	if p.Mailed {
		// The search also finds mail that only mentions this person. An answer
		// to somebody else, who may share an address with them, has to be out
		// of its way.
		if err := w.sort(ctx); err != nil {
			return err
		}
		requests, err := w.Store.Requests(ctx, p.RunID)
		if err != nil {
			return err
		}
		var ids []string
		for _, q := range requests {
			if q.MessageID != "" {
				ids = append(ids, q.MessageID)
			}
		}
		if err := w.Mailbox.Purge(ctx, p, ids); err != nil {
			return err
		}
	}
	if err := w.Store.PurgeDone(ctx, p.RunID); err != nil {
		return err
	}
	w.Log.Info("a person's data was deleted", "run", p.RunID)
	return nil
}
