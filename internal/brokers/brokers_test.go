package brokers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func load(t *testing.T, name string) *List {
	t.Helper()
	l, err := Load(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// The numbers the person reads on the US page: "about 215 to 260 European and
// worldwide companies" and "about 550 US companies".
func TestSelectMatchesTheNumbersWePublish(t *testing.T) {
	l := load(t, "full")
	excluded := []string{"financial-b2b", "requires-id"}
	for _, country := range []string{"DE", "AT", "FR", "NL", "ES", "PL", "GB", "SE", "IE", "IS", "LI", "NO"} {
		without := len(l.Select(Choice{Country: country, Regions: []string{"eu"}, ExcludedCategories: excluded}))
		with := len(l.Select(Choice{Country: country, Regions: []string{"eu"}, US: true, ExcludedCategories: excluded}))
		t.Logf("%s: %d, with US brokers %d", country, without, with)
		if without < 200 || without > 275 {
			t.Errorf("%s: %d brokers, but the text says about 215 to 260", country, without)
		}
		if us := with - without; us < 500 || us > 600 {
			t.Errorf("%s: %d US brokers, but the text says about 550", country, us)
		}
	}
}

func TestImageHasTheSameDelistd(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if want := "\nFROM ghcr.io/drumandbytes/delistd:" + Version() + "@sha256:"; !strings.Contains(string(b), want) {
		t.Errorf("the lists are from Delistd %s, but the Dockerfile takes its program from another release", Version())
	}
}

func TestSelectRules(t *testing.T) {
	l, err := parse([]byte(`
brokers:
  - {id: eu-one, name: A, email: a@a.example, region: eu, category: marketing}
  - {id: us-one, name: B, email: b@b.example, region: us, category: marketing}
  - {id: world, name: C, email: c@c.example, region: global, category: marketing}
  - {id: no-mail, name: D, email: "", region: eu, category: marketing}
  - {id: german, name: E, email: e@e.example, region: eu, category: marketing, countries: [DE]}
  - {id: french, name: F, email: f@f.example, region: eu, category: marketing, countries: [FR]}
  - {id: credit, name: G, email: g@g.example, region: eu, category: financial-b2b}
  - {id: ai, name: H, email: h@h.example, region: eu, category: ai-provider}
  - {id: device, name: I, email: i@i.example, region: global, category: device-id-only}
  - {id: us-form-for-germans, name: J, email: j@j.example, region: us, category: marketing, email_countries: [FR]}
  - {id: us-for-germans, name: K, email: k@k.example, region: us, category: marketing, email_countries: [DE, FR]}
`))
	if err != nil {
		t.Fatal(err)
	}
	ids := func(c Choice) []string {
		var out []string
		for _, b := range l.Select(c) {
			out = append(out, b.ID)
		}
		return out
	}
	base := Choice{Country: "DE", Regions: []string{"eu"}, ExcludedCategories: []string{"financial-b2b"}}
	if got, want := ids(base), []string{"eu-one", "world", "german"}; !slices.Equal(got, want) {
		t.Errorf("without US: %v, want %v", got, want)
	}
	base.US = true
	if got, want := ids(base), []string{"eu-one", "world", "german", "us-one", "us-for-germans"}; !slices.Equal(got, want) {
		t.Errorf("with US: %v, want %v (US last)", got, want)
	}
	base.ExcludedCategories = nil
	base.US = false
	if got, want := ids(base), []string{"eu-one", "world", "german", "credit"}; !slices.Equal(got, want) {
		t.Errorf("nothing excluded: %v, want %v", got, want)
	}
}

// No setting may bring in US brokers for someone who left the box off.
func TestUSBrokersNeedTheBox(t *testing.T) {
	for _, name := range []string{"full", "verified"} {
		for _, b := range load(t, name).Select(Choice{Country: "DE", Regions: []string{"eu", "us", "US", "global"}}) {
			if b.US() {
				t.Fatalf("%s: %s is a US broker and the box is off", name, b.ID)
			}
		}
	}
}

func TestWriteFileKeepsEntries(t *testing.T) {
	picked := load(t, "full").Select(Choice{Country: "DE", Regions: []string{"eu"}})[:25]
	path := filepath.Join(t.TempDir(), "brokers.yaml")
	if err := WriteFile(path, picked); err != nil {
		t.Fatal(err)
	}
	back, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if back.Len() != len(picked) {
		t.Fatalf("%d entries, want %d", back.Len(), len(picked))
	}
	for i, b := range back.All() {
		if b.ID != picked[i].ID || b.Name != picked[i].Name || b.Email != picked[i].Email || !slices.Equal(b.Countries, picked[i].Countries) {
			t.Errorf("entry %d changed: %+v, want %+v", i, b, picked[i])
		}
	}
}

func TestDomains(t *testing.T) {
	b := Broker{Email: "Privacy@Mail.Acme.example", Website: "https://www.acme.example/x"}
	if got, want := b.Domains(), []string{"mail.acme.example", "acme.example"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
