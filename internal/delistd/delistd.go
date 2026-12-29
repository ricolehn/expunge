// Package delistd runs the Delistd program for one person at a time.
//
// It relies only on what Delistd's stability policy covers: command names and
// flags, the keys of config.yaml and brokers.yaml, and the field names of
// `export --format json`. What a command prints is for people and is never
// parsed.
//
// Every person has their own directory with their own config.yaml, history.db
// and broker list. Delistd files a reply under whoever wrote to a broker last
// when several people share one inbox, and `history clear` keeps the replies;
// with one directory per person neither can mix people up or leave data
// behind.
package delistd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ricolehn/expunge/internal/brokers"
)

// profileID is the same for everyone, so no name ends up in a process list.
const profileID = "person"

// Program is the installed Delistd binary. Its commands never overlap.
type Program struct {
	Path      string // the binary
	Home      string // a directory of our own instead of the user's home
	MachineID string // DELISTD_MACHINE_ID_FILE: the key for the stored password depends on it

	mu sync.Mutex
}

// Mailbox is the shared account as Delistd needs it.
type Mailbox struct {
	Login    string
	Password string
	SMTPHost string
	SMTPPort int
	IMAPHost string
	IMAPPort int
	// AuthServerID is the name the provider signs its Authentication-Results
	// with. Empty for Gmail, which Delistd knows.
	AuthServerID string
}

// Person is what goes into the letters.
type Person struct {
	FirstName         string
	LastName          string
	NameVariants      []string
	Emails            []string
	Phone             string
	Address           string
	City              string
	State             string
	PostalCode        string
	Country           string // ISO code
	PreviousAddresses []string
	DateOfBirth       string
}

// Setup is everything Delistd has to know about one run.
type Setup struct {
	Person     Person
	Mailbox    Mailbox
	ReplyTo    string // the person's plus-address
	Folder     string // where Expunge files this person's mail
	Letter     string // custom template
	DailyLimit int    // Delistd's own limit, behind ours
	Brokers    []brokers.Broker
}

// Run is one person's Delistd directory.
type Run struct {
	prog *Program
	dir  string
}

// Open returns the run stored in dir, which Write creates.
func (p *Program) Open(dir string) *Run { return &Run{prog: p, dir: dir} }

func (r *Run) config() string  { return filepath.Join(r.dir, "config.yaml") }
func (r *Run) brokers() string { return filepath.Join(r.dir, "brokers.yaml") }

// Ready reports whether Write has completed for this run.
func (r *Run) Ready() bool {
	_, err := os.Stat(r.config())
	return err == nil
}

type fileConfig struct {
	Profiles []fileProfile `yaml:"profiles"`
	Email    struct {
		From string `yaml:"from"`
		SMTP struct {
			Host     string `yaml:"host"`
			Port     int    `yaml:"port"`
			Username string `yaml:"username"`
			Password string `yaml:"password"`
		} `yaml:"smtp"`
	} `yaml:"email"`
	Inbox struct {
		Enabled      bool   `yaml:"enabled"`
		Server       string `yaml:"server"`
		Port         int    `yaml:"port"`
		Email        string `yaml:"email"`
		Password     string `yaml:"password"`
		Folder       string `yaml:"folder"`
		AutoArchive  bool   `yaml:"auto_archive"`
		AuthServerID string `yaml:"auth_server_id,omitempty"`
	} `yaml:"inbox"`
	Options struct {
		Template       string `yaml:"template"`
		CustomTemplate string `yaml:"custom_template"`
		RateLimitMs    int    `yaml:"rate_limit_ms"`
		DailySendLimit int    `yaml:"daily_send_limit"`
	} `yaml:"options"`
}

type fileProfile struct {
	ID                string   `yaml:"id"`
	FirstName         string   `yaml:"first_name"`
	LastName          string   `yaml:"last_name"`
	Email             string   `yaml:"email"`
	AdditionalEmails  []string `yaml:"additional_emails,omitempty"`
	NameVariants      []string `yaml:"name_variants,omitempty"`
	Phone             string   `yaml:"phone,omitempty"`
	Address           string   `yaml:"address,omitempty"`
	City              string   `yaml:"city,omitempty"`
	State             string   `yaml:"state,omitempty"`
	ZipCode           string   `yaml:"zip_code,omitempty"`
	Country           string   `yaml:"country,omitempty"`
	PreviousAddresses []string `yaml:"previous_addresses,omitempty"`
	DateOfBirth       string   `yaml:"date_of_birth,omitempty"`
}

// Write creates or refreshes the run's configuration. The broker list is only
// written once: it is fixed when the run starts. The history stays.
//
// The file is written directly instead of with `profile add`, whose flags
// would put the person's details in the process list.
func (r *Run) Write(s Setup) error {
	var c fileConfig
	p := s.Person
	c.Profiles = []fileProfile{{
		ID: profileID, FirstName: p.FirstName, LastName: p.LastName,
		// Letters ask for answers to this address, so it has to be the
		// shared one. The person's own go into the letter as well.
		Email: s.ReplyTo, AdditionalEmails: p.Emails,
		NameVariants: p.NameVariants, Phone: p.Phone,
		Address: p.Address, City: p.City, State: p.State, ZipCode: p.PostalCode, Country: p.Country,
		PreviousAddresses: p.PreviousAddresses, DateOfBirth: p.DateOfBirth,
	}}
	// Delistd sends no Reply-To header, so answers go to the From address.
	c.Email.From = "Expunge <" + s.ReplyTo + ">"
	c.Email.SMTP.Host, c.Email.SMTP.Port = s.Mailbox.SMTPHost, s.Mailbox.SMTPPort
	c.Email.SMTP.Username, c.Email.SMTP.Password = s.Mailbox.Login, s.Mailbox.Password
	c.Inbox.Enabled = true
	c.Inbox.Server, c.Inbox.Port = s.Mailbox.IMAPHost, s.Mailbox.IMAPPort
	c.Inbox.Email, c.Inbox.Password = s.Mailbox.Login, s.Mailbox.Password
	c.Inbox.Folder, c.Inbox.AuthServerID = s.Folder, s.Mailbox.AuthServerID
	c.Options.Template, c.Options.CustomTemplate = "custom", s.Letter
	c.Options.RateLimitMs, c.Options.DailySendLimit = 30_000, s.DailyLimit

	out, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(r.brokers()); errors.Is(err, os.ErrNotExist) {
		if err := writeAtomic(r.brokers(), func(tmp string) error { return brokers.WriteFile(tmp, s.Brokers) }); err != nil {
			return err
		}
	}
	return writeAtomic(r.config(), func(tmp string) error { return os.WriteFile(tmp, out, 0o600) })
}

func writeAtomic(path string, write func(tmp string) error) error {
	tmp := path + ".new"
	if err := write(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Remove deletes the profile, the history, every stored reply and the config.
func (r *Run) Remove() error { return os.RemoveAll(r.dir) }

// Send asks one broker to delete the person's data. Look at Export for what
// happened: a refused email is not an error of the command.
//
// Delistd itself skips a broker it has a record of; retry is only for one
// whose last attempt is recorded as failed. The command is never interrupted,
// because an email that is cut off half-way may or may not have gone out.
func (r *Run) Send(ctx context.Context, brokerID string, retry bool) error {
	status := "never"
	if retry {
		status = "failed"
	}
	return r.exec(context.WithoutCancel(ctx), 2*time.Minute, "send", "--profile", profileID, "--status", status, "--broker", brokerID)
}

// Preview renders the letters for these brokers without sending anything or
// leaving a record.
func (r *Run) Preview(ctx context.Context, brokerIDs []string) error {
	return r.exec(ctx, 2*time.Minute, "send", "--dry-run", "--profile", profileID, "--broker", strings.Join(brokerIDs, ","))
}

// Monitor reads the replies in the person's folder from the last days. The
// hidden brokers are not in Delistd's list meanwhile, so that it files answers
// from a domain several brokers share under the one that is left. Answers in
// the thread of a letter still reach a hidden broker.
func (r *Run) Monitor(ctx context.Context, days int, hidden map[string]bool) error {
	list := r.brokers()
	if len(hidden) > 0 {
		all, err := brokers.ReadFile(list)
		if err != nil {
			return err
		}
		list = filepath.Join(r.dir, "reading.yaml")
		defer func() { _ = os.Remove(list) }()
		if err := brokers.WriteFile(list, slices.DeleteFunc(all.All(), func(b brokers.Broker) bool { return hidden[b.ID] })); err != nil {
			return err
		}
	}
	return r.with(ctx, list, 10*time.Minute, "monitor", "--days", strconv.Itoa(days))
}

// Confirm opens the confirmation link in the broker's newest reply. Delistd
// only follows https links on that broker's own domain.
//
// `confirm --pending` would be shorter, but it opens every link that didn't
// work again on each call, which means about a thousand visits to one dead
// link while a run waits for replies.
func (r *Run) Confirm(ctx context.Context, brokerID string) error {
	return r.exec(ctx, 3*time.Minute, "confirm", "--profile", profileID, "--broker", brokerID)
}

// Export returns everything Delistd recorded about the run.
func (r *Run) Export(ctx context.Context) (*Report, error) {
	out := filepath.Join(r.dir, "export.json")
	_ = os.Remove(out)
	defer func() { _ = os.Remove(out) }()
	if err := r.exec(ctx, time.Minute, "export", "--profile", profileID, "--format", "json", "-o", out); err != nil {
		return nil, err
	}
	doc, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	var rep Report
	if err := json.Unmarshal(doc, &rep); err != nil {
		return nil, fmt.Errorf("delistd export: %w", err)
	}
	return &rep, nil
}

// ErrNotStarted means that the program couldn't be started, so it certainly
// did nothing.
var ErrNotStarted = errors.New("the delistd program doesn't start")

// Error is a Delistd command that failed. Its text is safe to log; Output may
// hold names and addresses and is not.
type Error struct {
	Command string
	Err     error
	Output  string
}

func (e *Error) Error() string { return "delistd " + e.Command + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func (r *Run) exec(ctx context.Context, timeout time.Duration, args ...string) error {
	return r.with(ctx, r.brokers(), timeout, args...)
}

// with runs a command with a broker list of its own.
func (r *Run) with(ctx context.Context, list string, timeout time.Duration, args ...string) error {
	r.prog.mu.Lock()
	defer r.prog.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.prog.Path, append(args, "--config", r.config(), "--brokers", list)...)
	cmd.Dir = r.dir
	cmd.Env = r.prog.env()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return &Error{Command: args[0], Err: fmt.Errorf("%w: %w", ErrNotStarted, err)}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return &Error{Command: args[0], Err: err, Output: strings.TrimSpace(out.String())}
	}
	return nil
}

// env is all Delistd gets to see: none of Expunge's own settings, which
// include its secret.
func (p *Program) env() []string {
	env := []string{"HOME=" + p.Home, "DELISTD_MACHINE_ID_FILE=" + p.MachineID, "TZ=UTC", "LANG=C.UTF-8"}
	for _, k := range []string{"PATH", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Version returns the first line that `delistd --version` prints.
func (p *Program) Version(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Path, "--version")
	cmd.Env = p.env()
	out, err := cmd.Output()
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return line, err
}
