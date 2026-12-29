// Package brokers picks the companies a person's request goes to.
//
// The lists in data/ are Delistd's own, copied from the release named in
// data/VERSION, which must be the release whose binary the image contains.
// scripts/update-delistd.sh updates both together.
package brokers

import (
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

//go:embed data/brokers.yaml
var fullYAML []byte

//go:embed data/brokers-verified.yaml
var verifiedYAML []byte

//go:embed data/VERSION
var version string

// Version is the Delistd release the lists come from.
func Version() string { return strings.TrimSpace(version) }

// RegionUS marks the brokers that are only contacted if the person chose them.
const RegionUS = "us"

// neverContacted are the categories Delistd leaves out by default too: AI
// providers need their own letter, and device-only trackers can't find anyone
// without an advertising ID.
var neverContacted = []string{"ai-provider", "device-id-only"}

// Broker is one entry of the list.
type Broker struct {
	ID        string   `yaml:"id"`
	Name      string   `yaml:"name"`
	Email     string   `yaml:"email"`
	Website   string   `yaml:"website"`
	OptOutURL string   `yaml:"opt_out_url"`
	Region    string   `yaml:"region"`
	Category  string   `yaml:"category"`
	Countries []string `yaml:"countries"`       // people it handles; empty means everyone
	MailFrom  []string `yaml:"email_countries"` // people it takes email from; empty means everyone

	entry *yaml.Node // as Delistd wrote it, for WriteFile
}

// US reports whether the broker belongs to the group a person has to opt in to.
func (b Broker) US() bool { return strings.EqualFold(b.Region, RegionUS) }

// Domains are the host names the broker's own mail and pages come from.
func (b Broker) Domains() []string {
	var out []string
	if _, d, ok := strings.Cut(b.Email, "@"); ok {
		out = append(out, strings.ToLower(strings.TrimSpace(d)))
	}
	if u, err := url.Parse(b.Website); err == nil {
		if h := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www."); h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// freeMail are mail providers some brokers use instead of a domain of their
// own. An answer from there says nothing about who sent it.
var freeMail = []string{"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "yahoo.com", "aol.com",
	"icloud.com", "proton.me", "protonmail.com", "gmx.de", "gmx.net", "web.de", "zoho.com"}

// Senders are the addresses and domains that identify this broker as the
// sender of an answer.
func (b Broker) Senders() []string {
	var out []string
	if b.Email != "" {
		out = append(out, strings.ToLower(b.Email))
	}
	for _, d := range b.Domains() {
		if !slices.Contains(freeMail, d) {
			out = append(out, d)
		}
	}
	return out
}

// List is a loaded broker list.
type List struct {
	all  []Broker
	byID map[string]Broker
}

// Load reads the built-in list called name: full or verified.
func Load(name string) (*List, error) {
	switch strings.ToLower(name) {
	case "full":
		return parse(fullYAML)
	case "verified":
		return parse(verifiedYAML)
	}
	return nil, fmt.Errorf("unknown broker list %q: use full or verified", name)
}

func parse(doc []byte) (*List, error) {
	var file struct {
		Brokers []yaml.Node `yaml:"brokers"`
	}
	if err := yaml.Unmarshal(doc, &file); err != nil {
		return nil, fmt.Errorf("broker list: %w", err)
	}
	l := &List{byID: make(map[string]Broker, len(file.Brokers))}
	for i := range file.Brokers {
		b := Broker{entry: &file.Brokers[i]}
		if err := file.Brokers[i].Decode(&b); err != nil {
			return nil, fmt.Errorf("broker list, entry %d: %w", i+1, err)
		}
		if b.ID == "" {
			return nil, fmt.Errorf("broker list, entry %d: no id", i+1)
		}
		if _, dup := l.byID[b.ID]; dup {
			return nil, fmt.Errorf("broker list: %q is listed twice", b.ID)
		}
		b.Email = strings.TrimSpace(b.Email)
		l.all = append(l.all, b)
		l.byID[b.ID] = b
	}
	return l, nil
}

// Broker returns one entry.
func (l *List) Broker(id string) (Broker, bool) {
	b, ok := l.byID[id]
	return b, ok
}

// Len is how many brokers the list has, contacted or not.
func (l *List) Len() int { return len(l.all) }

// Choice says which brokers a person's request goes to.
type Choice struct {
	Country            string   // ISO code of the person's country
	Regions            []string // besides global, which always counts
	US                 bool     // the person ticked the box
	ExcludedCategories []string
}

// Select returns the brokers that accept email, handle people in the country
// and are in a chosen region: Europe and worldwide first, then US.
//
// Delistd doesn't check any of this when brokers are named with --broker, so
// this is the only place that decides who may be contacted.
func (l *List) Select(c Choice) []Broker {
	var europe, us []Broker
	for _, b := range l.all {
		switch {
		case b.Email == "",
			!covers(b.Countries, c.Country),
			!covers(b.MailFrom, c.Country),
			hasFold(neverContacted, b.Category),
			hasFold(c.ExcludedCategories, b.Category):
			continue
		case b.US():
			if c.US {
				us = append(us, b)
			}
		case strings.EqualFold(b.Region, "global"), hasFold(c.Regions, b.Region):
			europe = append(europe, b)
		}
	}
	return append(europe, us...)
}

func covers(countries []string, country string) bool {
	return len(countries) == 0 || hasFold(countries, country)
}

func hasFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(e string) bool { return strings.EqualFold(strings.TrimSpace(e), s) })
}

// WriteFile stores brokers as a list file for Delistd's --brokers flag.
//
// Every run gets a file with only its own brokers. Delistd can't contact
// anyone who isn't in it, and an update of the list doesn't change a run that
// has already started.
func WriteFile(path string, brokers []Broker) error {
	var file struct {
		Brokers []*yaml.Node `yaml:"brokers"`
	}
	for _, b := range brokers {
		file.Brokers = append(file.Brokers, b.entry)
	}
	out, err := yaml.Marshal(file)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o600)
}

// ReadFile loads a list written by WriteFile.
func ReadFile(path string) (*List, error) {
	doc, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(doc)
}

// All returns every entry in list order.
func (l *List) All() []Broker { return l.all }
