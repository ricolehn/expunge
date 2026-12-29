package config

import (
	"maps"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

var good = map[string]string{
	"EXPUNGE_BASE_URL":           "https://expunge.example.com",
	"EXPUNGE_SECRET":             "0123456789abcdef0123456789abcdef",
	"EXPUNGE_ADMIN_EMAIL":        "you@example.com",
	"EXPUNGE_OPERATOR_NAME":      "Olivia Operator",
	"EXPUNGE_GMAIL_ADDRESS":      "OurExpunge@gmail.com",
	"EXPUNGE_GMAIL_APP_PASSWORD": "abcd efgh ijkl mnop",
}

func load(change map[string]string) (*Config, error) {
	env := maps.Clone(good)
	maps.Copy(env, change)
	return Load(func(k string) string { return env[k] })
}

func TestDefaults(t *testing.T) {
	c, err := load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !c.DryRun {
		t.Error("dry run is not on by default")
	}
	if c.DailyPerUser != 200 || c.DailyTotal != 0 || c.MaxActive != 2 {
		t.Errorf("limits: %d per person, %d in total, %d active", c.DailyPerUser, c.DailyTotal, c.MaxActive)
	}
	if c.ReplyWait != 45*24*time.Hour || c.DeleteAfter != 30*24*time.Hour {
		t.Errorf("waits %v, deletes after %v", c.ReplyWait, c.DeleteAfter)
	}
	if c.OfferUS {
		t.Error("US companies are offered by default")
	}
	if c.Mail.Password != "abcdefghijklmnop" {
		t.Errorf("app password %q", c.Mail.Password)
	}
	if got := c.Mail.PlusAddress("abc"); got != "ourexpunge+abc@gmail.com" {
		t.Errorf("plus address %q", got)
	}
	if got := c.URL("/confirm/x"); got != "https://expunge.example.com/confirm/x" {
		t.Errorf("link %q", got)
	}
}

func TestProblems(t *testing.T) {
	for _, tt := range []struct{ key, value, want string }{
		{"EXPUNGE_BASE_URL", "", "is not set"},
		{"EXPUNGE_BASE_URL", "http://expunge.example.com", "must start with https"},
		{"EXPUNGE_BASE_URL", "https://example.com/expunge", "without a path"},
		{"EXPUNGE_SECRET", "change-me", "openssl rand"},
		{"EXPUNGE_SECRET", "short", "openssl rand"},
		{"EXPUNGE_ADMIN_EMAIL", "nobody", "not an email address"},
		{"EXPUNGE_GMAIL_ADDRESS", "ourexpunge+x@gmail.com", "without a + part"},
		{"EXPUNGE_DRY_RUN", "flase", "must be true or false"},
		{"EXPUNGE_BROKER_LIST", "all", "full or verified"},
		{"EXPUNGE_BROKER_REGIONS", "eu,us", "EXPUNGE_OFFER_US_BROKERS"},
		{"EXPUNGE_DAILY_PER_USER", "0", "whole number"},
		{"EXPUNGE_DAILY_TOTAL", "many", "whole number"},
		{"EXPUNGE_DAILY_TOTAL", "0", "whole number"},
	} {
		if _, err := load(map[string]string{tt.key: tt.value}); err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), tt.key) {
			t.Errorf("%s=%q: %v, want something about %q", tt.key, tt.value, err, tt.want)
		}
	}
}

// Real emails need everything that names the operator and opens the mailbox.
func TestRealEmailsNeedMore(t *testing.T) {
	for _, key := range []string{"EXPUNGE_GMAIL_APP_PASSWORD", "EXPUNGE_OPERATOR_NAME"} {
		if _, err := load(map[string]string{key: ""}); err != nil {
			t.Errorf("dry run without %s: %v", key, err)
		}
		if _, err := load(map[string]string{key: "", "EXPUNGE_DRY_RUN": "false"}); err == nil {
			t.Errorf("real emails without %s are accepted", key)
		}
	}
	if _, err := load(map[string]string{"EXPUNGE_GMAIL_APP_PASSWORD": "change-me", "EXPUNGE_DRY_RUN": "false"}); err == nil {
		t.Error("the placeholder password is accepted")
	}
	if c, err := load(map[string]string{"EXPUNGE_DRY_RUN": "false"}); err != nil || c.DryRun {
		t.Errorf("dry run %v, %v", c.DryRun, err)
	}
}

func TestDailyTotal(t *testing.T) {
	for v, want := range map[string]int{"": 0, "auto": 0, " Auto ": 0, "50": 50, "400": 400} {
		if c, err := load(map[string]string{"EXPUNGE_DAILY_TOTAL": v}); err != nil || c.DailyTotal != want || len(c.Warnings) != 0 {
			t.Errorf("%q: %d, %v, %v", v, c.DailyTotal, err, c.Warnings)
		}
	}
	for _, change := range []map[string]string{{"EXPUNGE_DAILY_TOTAL": "450"}, {"EXPUNGE_DAILY_TOTAL": "50", "EXPUNGE_OFFER_US_BROKERS": "true"}} {
		if c, err := load(change); err != nil || len(c.Warnings) != 1 {
			t.Errorf("%v: %v, %v", change, err, c.Warnings)
		}
	}
}

func TestLocalhostWithoutHTTPS(t *testing.T) {
	for _, u := range []string{"http://localhost:8080", "http://127.0.0.1:8080"} {
		if c, err := load(map[string]string{"EXPUNGE_BASE_URL": u}); err != nil || c.Secure() {
			t.Errorf("%s: %v", u, err)
		}
	}
}

// Every setting has to be explained in .env.example, and nothing else may be
// in there.
func TestEnvExample(t *testing.T) {
	doc, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^#?\s?(EXPUNGE_[A-Z_]+)=(.*)$`).FindAllStringSubmatch(string(doc), -1) {
		listed[m[1]] = strings.TrimSpace(m[2])
	}
	read := map[string]bool{}
	_, _ = Load(func(k string) string { read[k] = true; return "" })
	for k := range read {
		if _, ok := listed[k]; !ok && k != "EXPUNGE_LISTEN" && k != "EXPUNGE_DATA_DIR" && k != "EXPUNGE_DELISTD" {
			t.Errorf("%s is missing in .env.example", k)
		}
	}
	for k := range listed {
		if !read[k] {
			t.Errorf("%s is in .env.example but nothing reads it", k)
		}
	}
	// With only the placeholders replaced, the example must work as it is.
	for k, v := range good {
		listed[k] = v
	}
	c, err := Load(func(k string) string { return listed[k] })
	if err != nil {
		t.Fatalf("the example doesn't load: %v", err)
	}
	if !c.DryRun || c.OfferUS || c.DailyTotal != 0 {
		t.Errorf("the example starts with dry run %v, US companies %v, %d a day", c.DryRun, c.OfferUS, c.DailyTotal)
	}
}
