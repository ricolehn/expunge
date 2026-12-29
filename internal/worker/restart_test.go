package worker

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/store"
)

// 4. A restart while sending causes no duplicate emails.
func TestRestartAfterEveryEmail(t *testing.T) {
	f := setup(t, 12, 0, nil)
	id := f.person("Alice", false)
	f.until("sent", day, func() bool {
		f.restart()
		return f.state(id) == store.StateWaiting
	})
	f.noDuplicates()
	if len(f.sent) != 12 {
		t.Errorf("%d emails, want 12", len(f.sent))
	}
	// A program that keeps restarting must not send faster either.
	for i := 1; i < len(f.sent); i++ {
		want := emailGap
		if i%batchSize == 0 {
			want = f.w.interval(f.cfg.DailyTotal, 1) - time.Duration(batchSize-1)*emailGap
		}
		if gap := f.sent[i].at.Sub(f.sent[i-1].at); gap < want {
			t.Errorf("%v between emails %d and %d, want at least %v", gap, i-1, i, want)
		}
	}
}

// The same with a program that isn't stopped but killed, at random moments:
// before, during and after an email, or while it writes something down.
func TestKilledAtRandomMoments(t *testing.T) {
	f := setup(t, 40, 0, nil)
	id := f.person("Alice", false)
	f.ok(f.w.Store.Close())

	clock := filepath.Join(t.TempDir(), "clock")
	now, err := f.clock.MarshalText()
	f.ok(err)
	f.ok(os.WriteFile(clock, now, 0o600))
	f.g.SetClock(func() time.Time { // when the step began that sends the email
		var at time.Time
		doc, err := os.ReadFile(clock)
		if err := errors.Join(err, at.UnmarshalText(doc)); err != nil {
			t.Error(err)
		}
		return at
	})
	doc, err := json.Marshal(job{Config: f.cfg, List: f.list, Delistd: f.w.Delistd.Path, CA: f.g.CAPEM, Clock: clock})
	f.ok(err)
	file := filepath.Join(t.TempDir(), "job")
	f.ok(os.WriteFile(file, doc, 0o600))

	kills := 0
	pace := time.Duration(0) // how long this computer takes for a start and the first email
	for done := false; !done; kills++ {
		if kills > 300 {
			t.Fatal("it never finishes")
		}
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), asWorker+"="+file)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		f.ok(cmd.Start())
		if began := time.Now(); pace == 0 {
			for len(f.g.Emails()) == 0 && time.Since(began) < time.Minute {
				time.Sleep(time.Millisecond)
			}
			pace = time.Since(began)
		} else {
			time.Sleep(rand.N(4 * pace))
		}
		target := -cmd.Process.Pid // everything, as when a container is killed
		if rand.IntN(3) == 0 {
			target = cmd.Process.Pid // only Expunge; Delistd goes on alone
		}
		f.ok(syscall.Kill(target, syscall.SIGKILL))
		_ = cmd.Wait()
		func() {
			s, err := store.Open(f.cfg.Database(), f.cfg.Secret)
			f.ok(err)
			defer func() { _ = s.Close() }()
			r, err := s.Run(t.Context(), id)
			f.ok(err)
			done = r.State == store.StateWaiting
		}()
	}

	time.Sleep(200 * time.Millisecond) // a Delistd that was left alone may still be sending
	doc, err = os.ReadFile(clock)
	f.ok(err)
	f.ok(f.clock.UnmarshalText(doc))
	f.restart()
	f.collect()
	f.noDuplicates()
	requests, err := f.w.Store.Requests(t.Context(), id)
	f.ok(err)
	count := map[store.RequestState]int{}
	got := f.to(id)
	for _, q := range requests {
		count[q.State]++
		if q.State == store.RequestSent && got[q.BrokerID] != 1 {
			t.Errorf("%s: recorded as sent, but %d emails", q.BrokerID, got[q.BrokerID])
		}
		if q.State != store.RequestSent && q.State != store.RequestUnconfirmed {
			t.Errorf("%s is %s", q.BrokerID, q.State)
		}
	}
	t.Logf("killed %d times, pace %v: %v, %d emails arrived", kills, pace, count, len(f.sent))
	if count[store.RequestUnconfirmed] == 0 {
		t.Log("no kill hit an email on its way this time")
	}
	// It works on one email at a time, so a kill costs at most one.
	if lost := len(requests) - len(f.sent); lost > kills || len(requests) != 40 {
		t.Errorf("%d kills cost %d of %d emails", kills, lost, len(requests))
	}
	for i := 1; i < len(f.sent); i++ {
		if gap := f.sent[i].email.At.Sub(f.sent[i-1].email.At); gap < emailGap {
			t.Errorf("only %v between emails %d and %d", gap, i-1, i)
		}
	}
}

// The three things that can have happened when the program dies between
// deciding to send an email and writing down the outcome.
func TestInterruptedRequest(t *testing.T) {
	for name, c := range map[string]struct {
		crash func(f *fixture, id string, q *store.Request)
		mails int
		state store.RequestState
	}{
		"before the email": {func(*fixture, string, *store.Request) {}, 0, store.RequestUnconfirmed},
		"after the email": {func(f *fixture, id string, q *store.Request) {
			f.ok(f.w.Delistd.Open(f.cfg.RunDir(id)).Send(f.Context(), q.BrokerID, false))
		}, 1, store.RequestSent},
		"refused": {func(f *fixture, id string, q *store.Request) {
			f.g.RefuseLogin(true)
			f.ok(f.w.Delistd.Open(f.cfg.RunDir(id)).Send(f.Context(), q.BrokerID, false))
			f.g.RefuseLogin(false)
		}, 1, store.RequestSent},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 3, 0, nil)
			id := f.person("Alice", false)
			f.step() // prepares the files and sends the first one
			q, err := f.w.Store.Claim(t.Context(), id, store.Limits{PerPerson: 200, Total: 200})
			f.ok(err)
			c.crash(f, id, q)
			f.restart()
			f.until("sent", 2*day, func() bool { return f.state(id) == store.StateWaiting })
			f.noDuplicates()
			if n := f.to(id)[q.BrokerID]; n != c.mails {
				t.Errorf("%d emails, want %d", n, c.mails)
			}
			requests, err := f.w.Store.Requests(t.Context(), id)
			f.ok(err)
			for _, r := range requests {
				want := store.RequestSent
				if r.BrokerID == q.BrokerID {
					want = c.state
				}
				if r.State != want {
					t.Errorf("%s is %s, want %s", r.BrokerID, r.State, want)
				}
			}
			for _, m := range f.adminMail() {
				t.Errorf("a restart is no reason to write to the admin: %s", m.Subject)
			}
		})
	}
}
