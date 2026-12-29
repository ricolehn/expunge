// Package config reads Expunge's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config holds every setting. See .env.example for what each one does.
type Config struct {
	BaseURL      *url.URL
	Secret       []byte
	OperatorName string
	AdminEmail   string

	Mail Mail

	DryRun bool

	BrokerList         string
	BrokerRegions      []string
	OfferUS            bool
	ExcludedCategories []string

	DailyPerUser int
	DailyTotal   int // 0 rises by itself, see Quota
	MaxActive    int
	ReplyWait    time.Duration
	DeleteAfter  time.Duration

	Listen  string
	DataDir string
	Delistd string

	// Warnings are settings that work but are probably not what was meant.
	Warnings []string
}

// Mail is the shared account.
type Mail struct {
	Address      string
	Password     string
	SMTPHost     string
	SMTPPort     int
	IMAPHost     string
	IMAPPort     int
	AuthServerID string
}

// PlusAddress is the address answers for one person go to.
func (m Mail) PlusAddress(tag string) string {
	local, domain, _ := strings.Cut(m.Address, "@")
	return local + "+" + tag + "@" + domain
}

// Paths inside the data directory.
func (c *Config) Database() string         { return filepath.Join(c.DataDir, "expunge.db") }
func (c *Config) DelistdHome() string      { return filepath.Join(c.DataDir, "delistd") }
func (c *Config) MachineID() string        { return filepath.Join(c.DelistdHome(), "machine-id") }
func (c *Config) RunDir(run string) string { return filepath.Join(c.DataDir, "runs", run) }

// Secure reports whether the site is reached over HTTPS.
func (c *Config) Secure() bool { return c.BaseURL.Scheme == "https" }

// URL is an absolute link to a page of the site.
func (c *Config) URL(path string) string { return c.BaseURL.JoinPath(path).String() }

const placeholder = "change-me"

type reader struct {
	get  func(string) string
	errs []error
}

func (r *reader) fail(key, format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("%s: %s", key, fmt.Sprintf(format, args...)))
}

func (r *reader) text(key, def string) string {
	if v := strings.TrimSpace(r.get(key)); v != "" {
		return v
	}
	return def
}

func (r *reader) number(key string, def, min, max int) int {
	v := r.text(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		r.fail(key, "must be a whole number from %d to %d, not %q", min, max, v)
		return def
	}
	return n
}

// auto is a number, or 0 for the word auto and if nothing is set.
func (r *reader) auto(key string, min, max int) int {
	if strings.EqualFold(r.text(key, "auto"), "auto") {
		return 0
	}
	return r.number(key, 0, min, max)
}

// flag accepts only clear answers: a typo in EXPUNGE_DRY_RUN must not start
// real emails.
func (r *reader) flag(key string, def bool) bool {
	switch v := strings.ToLower(r.text(key, "")); v {
	case "":
		return def
	case "true", "yes", "1", "on":
		return true
	case "false", "no", "0", "off":
		return false
	default:
		r.fail(key, "must be true or false, not %q", v)
		return def
	}
}

// list splits a comma-separated value. An unset key gives the default, a key
// set to "none" gives nothing.
func (r *reader) list(key, def string) []string {
	v := strings.ToLower(r.text(key, def))
	if v == "none" {
		return nil
	}
	var out []string
	for e := range strings.SplitSeq(v, ",") {
		if e = strings.TrimSpace(e); e != "" && !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

func (r *reader) address(key string) string {
	v := r.text(key, "")
	if v == "" {
		r.fail(key, "is not set")
		return ""
	}
	a, err := mail.ParseAddress(v)
	if err != nil || a.Address != v || a.Name != "" {
		r.fail(key, "is not an email address: %q", v)
		return ""
	}
	return v
}

// Load reads the settings with get, normally os.Getenv, and reports every
// problem at once.
func Load(get func(string) string) (*Config, error) {
	r := &reader{get: get}
	c := &Config{
		OperatorName: r.text("EXPUNGE_OPERATOR_NAME", ""),
		AdminEmail:   r.address("EXPUNGE_ADMIN_EMAIL"),
		DryRun:       r.flag("EXPUNGE_DRY_RUN", true),
		Mail: Mail{
			Address:      strings.ToLower(r.address("EXPUNGE_GMAIL_ADDRESS")),
			SMTPHost:     r.text("EXPUNGE_SMTP_HOST", "smtp.gmail.com"),
			SMTPPort:     r.number("EXPUNGE_SMTP_PORT", 587, 1, 65535),
			IMAPHost:     r.text("EXPUNGE_IMAP_HOST", "imap.gmail.com"),
			IMAPPort:     r.number("EXPUNGE_IMAP_PORT", 993, 1, 65535),
			AuthServerID: r.text("EXPUNGE_AUTH_SERVER_ID", ""),
		},
		BrokerList:         strings.ToLower(r.text("EXPUNGE_BROKER_LIST", "full")),
		BrokerRegions:      r.list("EXPUNGE_BROKER_REGIONS", "eu"),
		OfferUS:            r.flag("EXPUNGE_OFFER_US_BROKERS", false),
		ExcludedCategories: r.list("EXPUNGE_EXCLUDED_CATEGORIES", "financial-b2b,requires-id"),
		DailyPerUser:       r.number("EXPUNGE_DAILY_PER_USER", 200, 1, 2000),
		DailyTotal:         r.auto("EXPUNGE_DAILY_TOTAL", 1, 2000),
		MaxActive:          r.number("EXPUNGE_MAX_ACTIVE_USERS", 2, 1, 50),
		ReplyWait:          days(r.number("EXPUNGE_REPLY_WAIT_DAYS", 45, 1, 365)),
		DeleteAfter:        days(r.number("EXPUNGE_DELETE_AFTER_DAYS", 30, 1, 365)),
		Listen:             r.text("EXPUNGE_LISTEN", ":8080"),
		DataDir:            r.text("EXPUNGE_DATA_DIR", "/data"),
		Delistd:            r.text("EXPUNGE_DELISTD", "/usr/local/bin/delistd"),
	}

	c.BaseURL = r.baseURL()
	c.Secret = r.secret()
	gmail := strings.HasSuffix(c.Mail.SMTPHost, "gmail.com")

	if c.Mail.Address != "" && strings.Contains(c.Mail.Address, "+") {
		r.fail("EXPUNGE_GMAIL_ADDRESS", "must be the account's own address, without a + part")
	}
	c.Mail.Password = r.text("EXPUNGE_GMAIL_APP_PASSWORD", "")
	if gmail {
		// Google shows app passwords in four groups, but they have no spaces.
		c.Mail.Password = strings.ReplaceAll(c.Mail.Password, " ", "")
	}
	if c.Mail.Password == placeholder {
		c.Mail.Password = ""
	}
	if !c.DryRun {
		if c.Mail.Password == "" {
			r.fail("EXPUNGE_GMAIL_APP_PASSWORD", "is needed to send real emails")
		}
		if c.OperatorName == "" {
			r.fail("EXPUNGE_OPERATOR_NAME", "is needed to send real emails: the privacy notice and the authorization have to name who runs this site")
		}
	}

	if c.BrokerList != "full" && c.BrokerList != "verified" {
		r.fail("EXPUNGE_BROKER_LIST", "must be full or verified, not %q", c.BrokerList)
	}
	for _, region := range c.BrokerRegions {
		switch region {
		case "eu":
		case "global":
			// always included
		case "us":
			r.fail("EXPUNGE_BROKER_REGIONS", "can't include us: US companies are each person's own choice. Set EXPUNGE_OFFER_US_BROKERS=true to offer them")
		default:
			r.fail("EXPUNGE_BROKER_REGIONS", "knows eu and global, not %q", region)
		}
	}

	if gmail && c.DailyTotal > 400 {
		c.Warnings = append(c.Warnings, fmt.Sprintf("EXPUNGE_DAILY_TOTAL is %d: personal Gmail accounts can be blocked at about 500 emails a day, and emails to users count too", c.DailyTotal))
	}
	if c.OfferUS && c.DailyTotal > 0 && c.DailyTotal < 200 {
		c.Warnings = append(c.Warnings, fmt.Sprintf("EXPUNGE_OFFER_US_BROKERS is on with EXPUNGE_DAILY_TOTAL=%d: a run with US companies takes about %d days to send", c.DailyTotal, (800+c.DailyTotal-1)/c.DailyTotal))
	}
	return c, errors.Join(r.errs...)
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

func (r *reader) baseURL() *url.URL {
	const key = "EXPUNGE_BASE_URL"
	v := r.text(key, "")
	u, err := url.Parse(v)
	switch {
	case v == "":
		r.fail(key, "is not set")
	case err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http"):
		r.fail(key, "must look like https://expunge.example.com, not %q", v)
	case strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil:
		r.fail(key, "must be only the address of the site, without a path: %q", v)
	case u.Scheme == "http" && !local(u.Hostname()):
		r.fail(key, "must start with https://. Plain http only works on localhost")
	default:
		u.Path = "/"
		return u
	}
	return &url.URL{Scheme: "https", Host: "invalid"}
}

func local(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (r *reader) secret() []byte {
	const key = "EXPUNGE_SECRET"
	v := r.text(key, "")
	if v == placeholder || len(v) < 32 {
		r.fail(key, "must be a random text of at least 32 characters. Make one with: openssl rand -hex 32")
	}
	return []byte(v)
}
