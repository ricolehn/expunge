package web

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
	"github.com/ricolehn/expunge/internal/testmail"
	"github.com/ricolehn/expunge/internal/worker"
)

// whole is the complete program: the pages, the worker, the real Delistd and
// a fake mail account, with a clock that jumps to whatever is due next.
type whole struct {
	*site
	w       *worker.Worker
	g       *testmail.Gmail
	bin     string
	list    *brokers.List
	first   time.Time
	seen    int
	answers map[string]func(testmail.Email) // by company address
	sent    []request                       // in the order they went out
}

// request is an email to a company.
type request struct {
	tag, to string
	us      bool
	at      time.Time
}

func startWhole(t *testing.T, european, american int, change func(*config.Config)) *whole {
	t.Helper()
	bin, g := testmail.Delistd(t), testmail.New(t)
	s := prepare(t, func(c *config.Config) {
		c.Mail = config.Mail{Address: g.Address, Password: g.Password, SMTPHost: g.Host, SMTPPort: g.SMTPPort, IMAPHost: g.Host, IMAPPort: g.IMAPPort, AuthServerID: "mx.google.com"}
		change(c)
	})
	s.ok(os.MkdirAll(s.cfg.DelistdHome(), 0o700))
	// Delistd uses the real clock and takes an answer that is older than the
	// request for one to an earlier request, so this one is ahead.
	s.clock = time.Now().Truncate(time.Second).Add(time.Hour)
	f := &whole{site: s, g: g, bin: bin, first: s.clock, answers: map[string]func(testmail.Email){}}
	g.SetClock(func() time.Time { return s.clock })

	list := "brokers:\n"
	for i := range european + american {
		id, region := fmt.Sprintf("eu%02d", i), "eu"
		if i >= european {
			id, region = fmt.Sprintf("us%02d", i-european), "us"
		}
		list += fmt.Sprintf("  - {id: %s, name: %s Data, email: privacy@%s.example, website: \"https://www.%s.example\", region: %s, category: marketing}\n", id, strings.ToUpper(id), id, id, region)
	}
	path := filepath.Join(t.TempDir(), "list.yaml")
	s.ok(os.WriteFile(path, []byte(list), 0o600))
	var err error
	f.list, err = brokers.ReadFile(path)
	s.ok(err)
	f.restart()
	return f
}

// restart replaces the program. What it didn't write down is gone.
func (f *whole) restart() {
	f.Helper()
	if f.store != nil {
		f.ok(f.store.Close())
	}
	f.open(f.list, func() {})
	f.w = worker.New(f.cfg, f.store, f.list, f.logger())
	f.w.Delistd.Path = f.bin
	f.w.Mailbox.TLS = &tls.Config{RootCAs: f.g.RootCAs}
	f.w.SMTP.TLS = f.w.Mailbox.TLS
}

// mail sends what Expunge writes to its users.
func (f *whole) mail() {
	for {
		if _, err := f.store.DueMail(f.Context()); errors.Is(err, store.ErrNotFound) {
			return
		}
		f.w.SendMail(f.Context())
	}
}

var reference = regexp.MustCompile(`\[XP-([A-Z2-9]{8})\]`)

func (f *whole) step() {
	f.Helper()
	next := f.w.Step(f.Context())
	f.mail()
	all := f.g.Emails()
	for _, e := range all[f.seen:] {
		m := reference.FindStringSubmatch(e.Subject)
		if m == nil {
			if !strings.HasSuffix(e.To, ".private.example") {
				f.Errorf("an email to %s: %s", e.To, e.Subject)
			}
			continue
		}
		f.sent = append(f.sent, request{strings.ToLower(m[1]), e.To, strings.HasPrefix(e.To, "privacy@us"), f.clock})
		if answer := f.answers[e.To]; answer != nil {
			answer(e)
		}
	}
	f.seen = len(all)
	f.clock = f.clock.Add(max(50*time.Millisecond, next.Sub(f.clock)))
}

func (f *whole) until(what string, limit time.Duration, done func() bool) {
	f.Helper()
	for end := f.clock.Add(limit); !done(); f.step() {
		if f.clock.After(end) {
			f.Fatalf("after %v: still not %s", limit, what)
		}
	}
}

func (f *whole) pass(d time.Duration) {
	f.Helper()
	end := f.clock.Add(d)
	f.until("later", d+2*time.Hour, func() bool { return !f.clock.Before(end) })
}

func (f *whole) to(tag string) []request {
	return slices.DeleteFunc(slices.Clone(f.sent), func(r request) bool { return r.tag != tag })
}

// link reads the newest email to somebody and returns the link in it.
func (f *whole) link(address string) string {
	f.Helper()
	f.mail()
	all := f.g.To(address)
	if len(all) == 0 {
		f.Fatalf("no email to %s", address)
	}
	l := regexp.MustCompile(`http\S+/confirm/\S+`).FindString(all[len(all)-1].Text)
	if l == "" {
		f.Fatalf("no link in the last email to %s", address)
	}
	return l
}

func (f *whole) subjects(address string) []string {
	var out []string
	for _, e := range f.g.To(address) {
		out = append(out, e.Subject)
	}
	return out
}

// traces looks for a text in all files and in the whole mail account.
func (f *whole) traces(texts ...string) []string {
	f.Helper()
	var found []string
	look := func(where string, content []byte) {
		for _, t := range texts {
			if strings.Contains(strings.ToLower(string(content)), strings.ToLower(t)) {
				found = append(found, t+" in "+where)
			}
		}
	}
	f.ok(filepath.WalkDir(f.cfg.DataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		look(path, b)
		return err
	}))
	for _, raw := range f.g.Everything() {
		look("the mail account", raw)
	}
	return found
}

// TestChecklist is the plan's list "Prove before the first real run", through
// the same pages, emails and commands that people use.
func TestChecklist(t *testing.T) {
	const perPerson, total = 7, 12
	f := startWhole(t, 10, 4, func(c *config.Config) {
		c.DailyPerUser, c.DailyTotal = perPerson, total
		c.ReplyWait, c.DeleteAfter = 4*day, 3*day // instead of 45 and 30, to save time
	})
	form := func(b *browser, first, last string) string {
		email := strings.ToLower(first) + "@" + strings.ToLower(last) + ".private.example"
		b.at("/details").press("Continue", map[string]string{"first_name": first, "last_name": last, "country": "DE", "email": email, "street": last + " Street 1"}).at("/us")
		return email
	}
	sign := func(b *browser, us, name string) {
		b.at("/us").press("Continue", map[string]string{"us": us}).at("/sign").press("Sign", map[string]string{"agree": "yes", "name": name}).at("/email")
	}
	const confirm = "Yes, it's mine. Start now"
	began := time.Now()
	lap := func(what string) { t.Logf("%5.1f s  %s", time.Since(began).Seconds(), what) }
	silent := func(when string) {
		f.pass(26 * time.Hour)
		if len(f.sent) != 0 {
			f.Fatalf("%s, a company got an email: %+v", when, f.sent)
		}
	}
	tag := func(b *browser) string { return b.run().Tag }

	// Alice doesn't hurry. Nothing may happen until she has done everything.
	alice := f.login("Alice")
	silent("before the form was filled in")
	aliceMail := form(alice.again(), "Alice", "Alberta")
	silent("before the authorization was signed")
	alice.again().press("Continue", map[string]string{"us": "yes"}).at("/sign")
	silent("before the authorization was signed")
	sign(alice.get("/us"), "yes", "Alice Alberta")
	silent("before the address was confirmed")
	late := f.link(aliceMail)
	alice.get(late).shows("Is this your email address?")
	silent("after the link was opened, but not confirmed")
	alice.get(late).shows("This link doesn't work any more") // after two days
	alice.again().at("/email").press("Send a new link", nil).at("/email")
	lap("nothing was sent before the address was confirmed")

	// Bob and Carol are ready at the same moment.
	bob, carol := f.login("Bob"), f.login("Carol")
	bobMail, carolMail := form(bob, "Bob", "Bertram"), form(carol, "Carol", "Carlson")
	sign(bob, "", "Bob Bertram")
	sign(carol, "", "Carol Carlson")
	aliceTag, bobTag, carolTag := tag(alice), tag(bob), tag(carol)

	// How the companies answer, by their number.
	company := func(i int) string { return fmt.Sprintf("privacy@eu%02d.example", i) }
	say := func(to, text string) {
		f.answers[to] = func(e testmail.Email) { f.g.Reply(e, testmail.Reply{From: to, Body: text}) }
	}
	for i := range 10 {
		switch i {
		case 0, 1:
			say(company(i), "We have deleted your personal data from our systems. Your erasure request has been completed.")
		case 2:
			say(company(i), "We do not hold any personal data about you. No records were found.")
		case 3:
			say(company(i), "Please complete your request with our web form: https://www.eu"+fmt.Sprintf("%02d", i)+".example/privacy-request-form")
		case 4:
			f.answers[company(i)] = func(e testmail.Email) { f.g.Bounce(e) }
		}
	}

	for _, x := range []struct {
		b    *browser
		mail string
	}{{alice, aliceMail}, {bob, bobMail}, {carol, carolMail}} {
		x.b.get(f.link(x.mail)).press(confirm, nil).at("/status")
		f.step()
	}
	alice.get("/status").shows("Your requests are on their way", "US companies are included")
	bob.get("/status").shows("Your requests are on their way", "US companies are not included")
	carol.get("/status").shows("You are next", "US companies are not included")

	// The program restarts again and again while it sends.
	for n := 1; f.run(carolTag).State != store.StateWaiting; n++ {
		if n%4 == 0 {
			f.restart()
		}
		f.step()
		if f.clock.After(f.first.Add(40 * day)) {
			t.Fatal("sending takes far too long")
		}
	}
	lap("everything is sent")
	t.Run("No broker email can go out without a confirmed address and a signed authorization", func(t *testing.T) {
		if len(f.sent) == 0 || f.sent[0].tag != aliceTag || f.run(aliceTag).SignedAt.IsZero() || f.sent[0].at.Before(f.run(aliceTag).ConfirmedAt) || f.run(aliceTag).ConfirmedAt.Before(f.run(aliceTag).SignedAt) {
			t.Errorf("the first email is %+v, signed at %v and confirmed at %v", f.sent[:1], f.run(aliceTag).SignedAt, f.run(aliceTag).ConfirmedAt)
		}
	})
	t.Run("A person never gets more than 200 broker emails in any 24 hours", func(t *testing.T) {
		most := map[string]int{}
		for _, a := range f.sent {
			count := map[string]int{}
			for _, b := range f.sent {
				if d := b.at.Sub(a.at); d >= 0 && d < day {
					count[b.tag]++
					count["all"]++
				}
			}
			for k, n := range count {
				most[k] = max(most[k], n)
			}
		}
		if max(most[aliceTag], most[bobTag], most[carolTag]) != perPerson || most["all"] != total {
			t.Errorf("in 24 hours: %v, allowed are %d per person and %d in all", most, perPerson, total)
		}
	})
	t.Run("A third person is queued and starts by themselves when a slot is free", func(t *testing.T) {
		if got := f.subjects(carolMail); len(got) != 3 || !strings.Contains(got[1], "queue") || !strings.Contains(got[2], "started") {
			t.Errorf("Carol got %q", got)
		}
		if got := f.subjects(bobMail); len(got) != 2 || !strings.Contains(got[1], "started") {
			t.Errorf("Bob didn't have to wait, but got %q", got)
		}
		if free, start := f.run(bobTag).SentAt, f.run(carolTag).StartedAt; start.Before(free) || start.Sub(free) > time.Minute {
			t.Errorf("Bob's last request went out at %v, Carol started at %v", free, start)
		}
	})
	t.Run("A restart while sending causes no duplicate emails", func(t *testing.T) {
		seen := map[string]int{}
		for _, r := range f.sent {
			seen[r.tag+r.to]++
		}
		if len(seen) != len(f.sent) || len(f.to(aliceTag)) != 14 || len(f.to(bobTag)) != 10 || len(f.to(carolTag)) != 10 {
			t.Errorf("%d emails to %d different companies; Alice %d, Bob %d, Carol %d", len(f.sent), len(seen), len(f.to(aliceTag)), len(f.to(bobTag)), len(f.to(carolTag)))
		}
	})
	t.Run("US brokers are only contacted if the person ticked the box", func(t *testing.T) {
		us := map[string]int{}
		for _, r := range f.sent {
			if r.us {
				us[r.tag]++
			}
		}
		if us[aliceTag] != 4 || us[bobTag] != 0 || us[carolTag] != 0 {
			t.Errorf("US companies contacted: Alice %d, Bob %d, Carol %d", us[aliceTag], us[bobTag], us[carolTag])
		}
	})

	f.until("answers are read", 3*time.Hour, func() bool { alice.again(); return alice.figures()["Deleted"] == "2" })
	t.Run("“Delete everything” removes the profile, history and Gmail messages", func(t *testing.T) {
		if got := f.traces("Bertram", bobTag); len(got) < 10 {
			t.Fatalf("this test looks in the wrong places: %v", got)
		}
		var letter testmail.Email
		for _, e := range f.g.Emails() {
			if e.To == company(5) && strings.Contains(e.Subject, strings.ToUpper(bobTag)) {
				letter = e
			}
		}
		bob.again().get("/data").shows("Cancel the run").press("Delete everything", map[string]string{"sure": "yes"}).at("/").shows("Everything about you is deleted.")
		f.step()
		if got := f.traces("Bertram"); len(got) != 0 {
			t.Errorf("still there: %v", got)
		}
		for _, folder := range f.g.Folders() {
			if strings.Contains(folder, bobTag) {
				t.Errorf("the label %s is still there", folder)
			}
		}
		if len(f.traces("Alberta")) == 0 || len(f.traces("Carlson")) == 0 {
			t.Error("the others' data is gone too")
		}
		bob.again().at("/").shows("Expunge has forgotten you", "was deleted from Expunge on")

		// a company answers too late
		f.g.Reply(letter, testmail.Reply{From: company(5), Body: "Dear Bob Bertram, we have deleted your data.", Quote: true})
		f.pass(2 * time.Hour)
		if got := f.traces("Bertram"); len(got) != 0 {
			t.Errorf("a late answer stays: %v", got)
		}
	})

	f.until("Alice's run is complete", 50*day, func() bool { return f.run(aliceTag).State == store.StateComplete })
	f.mail()
	lap("Alice's run is complete")
	t.Run("The groups in the summary add up to the number contacted", func(t *testing.T) {
		alice.again().at("/status").shows("3 of 14 companies say your data is gone", "European and worldwide companies Brokers contacted 10", "US companies Brokers contacted 4")
		want := map[string]string{"Deleted": "2", "No data about you": "1", "Rejected": "0", "No response": "9", "Skipped, needed a manual step": "1", "Still open or unclear": "0", "Not delivered": "1"}
		sum := 0
		got := map[string]int{} // both tables together
		for _, m := range figure.FindAllStringSubmatch(alice.page, -1) {
			n, _ := strconv.Atoi(m[2])
			got[m[1]] += n
			sum += n
		}
		for k, v := range want {
			if strconv.Itoa(got[k]) != v {
				t.Errorf("%s: %d, want %s", k, got[k], v)
			}
		}
		if sum != 14 {
			t.Errorf("the groups add up to %d", sum)
		}
		mails := f.g.To(aliceMail)
		if last := mails[len(mails)-1]; !regexp.MustCompile(`Brokers contacted: +14\n`).MatchString(last.Text) || !strings.Contains(last.Text, "https://www.eu03.example/privacy-request-form") {
			t.Errorf("the email says:\n%s", last.Text)
		}
	})
	// Without anybody doing anything, the rest is gone some time later.
	f.until("Carol's run is complete", 50*day, func() bool { return f.run(carolTag).State == store.StateComplete })
	lap("Carol's run is complete")
	f.pass(f.cfg.DeleteAfter + 2*time.Hour)
	lap("the time to keep the data is over")
	if got := f.traces("Alberta", "Carlson", "private.example"); len(got) != 0 {
		t.Errorf("after that time there is still: %v", got)
	}
	if sum, err := f.store.AllTotals(t.Context()); err != nil || sum.Runs != 2 || sum.Contacted != 24 {
		t.Errorf("totals: %+v %v", sum, err)
	}
	for _, private := range []string{"Alberta", "Bertram", "Carlson", "private.example", f.g.Password} {
		if strings.Contains(f.log.String(), private) {
			t.Errorf("the log contains %s:\n%s", private, f.log)
		}
	}
}

// run finds a run without a login, which only lasts a day.
func (f *whole) run(tag string) *store.Run {
	f.Helper()
	runs, err := f.store.Runs(f.Context())
	f.ok(err)
	for _, r := range runs {
		if r.Tag == tag {
			return r
		}
	}
	f.Fatalf("no run %s", tag)
	return nil
}
