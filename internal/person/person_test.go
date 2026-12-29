package person

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const shared = "ourexpunge@gmail.com"

func full(t *testing.T) Details {
	t.Helper()
	var d Details
	in := Details{
		FirstName: " Zoë ", LastName: "Müller-Łukasz", Country: "de", PreviousNames: []string{"Zoe Mueller", "", "Zoe Mueller"},
		Email: "zoe@private.example", OtherEmails: []string{"old@private.example", "ZOE@private.example"}, Phone: "+49 30 123456",
		Street: "Hauptstraße 1", City: "Köln", PostalCode: "50667", PreviousAddresses: []string{"Altweg 2, 10115 Berlin"}, BirthDate: "1990-04-23",
	}
	for _, s := range Steps {
		if bad := d.Merge(s, in, shared); len(bad) > 0 {
			t.Fatalf("%s: %v", s, bad)
		}
	}
	return d
}

func TestMerge(t *testing.T) {
	d := full(t)
	if !d.Complete() || d.FullName() != "Zoë Müller-Łukasz" || d.Country != "DE" {
		t.Errorf("got %+v", d)
	}
	if !slices.Equal(d.PreviousNames, []string{"Zoe Mueller"}) || !slices.Equal(d.OtherEmails, []string{"old@private.example"}) {
		t.Errorf("lists: %v, %v", d.PreviousNames, d.OtherEmails)
	}
}

func TestMergeRefuses(t *testing.T) {
	for _, tt := range []struct {
		step  Step
		in    Details
		field string
	}{
		{StepName, Details{LastName: "B", Country: "DE"}, "first_name"},
		{StepName, Details{FirstName: "12", LastName: "B", Country: "DE"}, "first_name"},
		{StepName, Details{FirstName: "A", LastName: "B"}, "country"},
		{StepName, Details{FirstName: "A", LastName: "B", Country: "CH"}, "country"}, // not in the first version
		{StepName, Details{FirstName: "A", LastName: "B", Country: "US"}, "country"},
		{StepName, Details{FirstName: strings.Repeat("a", 201), LastName: "B", Country: "DE"}, "first_name"},
		{StepContact, Details{}, "email"},
		{StepContact, Details{Email: "zoe"}, "email"},
		{StepContact, Details{Email: "zoe@localhost"}, "email"},
		{StepContact, Details{Email: "zoe@zoë.example"}, "email"},
		{StepContact, Details{Email: "Zoe <zoe@private.example>"}, "email"},
		{StepContact, Details{Email: "ourexpunge@gmail.com"}, "email"},
		{StepContact, Details{Email: "OurExpunge+x@gmail.com"}, "email"},
		{StepContact, Details{Email: "zoe@private.example", OtherEmails: []string{"nope"}}, "other_emails"},
		{StepContact, Details{Email: "zoe@private.example", Phone: "call me"}, "phone"},
		{StepAddress, Details{BirthDate: "23.04.1990"}, "birth_date"},
		{StepAddress, Details{BirthDate: "2990-04-23"}, "birth_date"},
	} {
		var d Details
		if bad := d.Merge(tt.step, tt.in, shared); bad[tt.field] == "" {
			t.Errorf("%s %+v: nothing wrong with %s: %v", tt.step, tt.in, tt.field, bad)
		}
	}
}

// Nothing a person enters may add a line to a letter or a header.
func TestNoExtraLines(t *testing.T) {
	var d Details
	d.Merge(StepName, Details{FirstName: "Eve\r\nBcc: x@y.example", LastName: "A\u2028B\u200b\x00", Country: "DE"}, shared)
	if strings.ContainsAny(d.FirstName+d.LastName, "\r\n\u2028\u200b\x00") {
		t.Errorf("%q", d.FullName())
	}
}

func TestMasked(t *testing.T) {
	d := full(t)
	m := d.Masked()
	doc, _ := json.Marshal(m)
	for _, secret := range []string{"oë", "üller", "zoe@", "private", "Mueller", "1234", "straße", "öln", "0667", "Altweg", "1990"} {
		if strings.Contains(string(doc), secret) {
			t.Errorf("%q is still in %s", secret, doc)
		}
	}
	if m.FirstName != "Z•••" || m.Email != "z•••@p•••.example" || m.Country != "DE" || m.Phone != "••• 56" {
		t.Errorf("masked as %s", doc)
	}
	if d.FirstName != "Zoë" {
		t.Error("masking changed the original")
	}
}

func TestSameName(t *testing.T) {
	if !SameName("  zoë  MÜLLER-łukasz ", "Zoë Müller-Łukasz") {
		t.Error("spelling with other case and spaces is refused")
	}
	if !SameName("Zoe\u0308 Mu\u0308ller", "Zoë Müller") {
		t.Error("the same letters from another keyboard are refused")
	}
	if SameName("Zoe Muller", "Zoë Müller") || SameName("", "Zoë") {
		t.Error("a different name is accepted")
	}
}
