// Package person holds the details someone enters, checks them and masks them.
package person

import (
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Details is everything that is sent to the brokers. There are no fields for
// ID documents, ID numbers or passwords, and there must never be any.
type Details struct {
	FirstName         string   `json:"first_name"`
	LastName          string   `json:"last_name"`
	Country           string   `json:"country"` // ISO code
	PreviousNames     []string `json:"previous_names,omitempty"`
	Email             string   `json:"email"`
	OtherEmails       []string `json:"other_emails,omitempty"`
	Phone             string   `json:"phone,omitempty"`
	Street            string   `json:"street,omitempty"`
	City              string   `json:"city,omitempty"`
	State             string   `json:"state,omitempty"`
	PostalCode        string   `json:"postal_code,omitempty"`
	PreviousAddresses []string `json:"previous_addresses,omitempty"`
	BirthDate         string   `json:"birth_date,omitempty"` // YYYY-MM-DD
}

// FullName is first and last name.
func (d Details) FullName() string { return strings.TrimSpace(d.FirstName + " " + d.LastName) }

// Emails lists every address the person entered, the main one first.
func (d Details) Emails() []string {
	if d.Email == "" {
		return nil
	}
	return append([]string{d.Email}, d.OtherEmails...)
}

// Step is one page of the form.
type Step string

// The steps in order.
const (
	StepName    Step = "name"
	StepContact Step = "contact"
	StepAddress Step = "address"
)

// Steps lists the pages of the form.
var Steps = []Step{StepName, StepContact, StepAddress}

const (
	maxText = 200
	maxList = 10
)

// Merge takes over the fields of one step from in and returns what is wrong
// with them, by field name.
func (d *Details) Merge(step Step, in Details, shared string) map[string]string {
	bad := map[string]string{}
	text := func(field, value string, required bool) string {
		value = squash(value)
		switch {
		case value == "" && required:
			bad[field] = "Please fill this in."
		case utf8.RuneCountInString(value) > maxText:
			bad[field] = "This is too long."
		}
		return value
	}
	list := func(field string, values []string) []string {
		var out []string
		for _, v := range values {
			if v = squash(v); v == "" || slices.Contains(out, v) {
				continue
			}
			if utf8.RuneCountInString(v) > maxText {
				bad[field] = "One of the lines is too long."
			}
			out = append(out, v)
		}
		if len(out) > maxList {
			bad[field] = "Please enter at most 10."
		}
		return out
	}

	switch step {
	case StepName:
		d.FirstName = text("first_name", in.FirstName, true)
		d.LastName = text("last_name", in.LastName, true)
		for field, v := range map[string]string{"first_name": d.FirstName, "last_name": d.LastName} {
			if v != "" && !strings.ContainsFunc(v, unicode.IsLetter) {
				bad[field] = "This doesn't look like a name."
			}
		}
		d.PreviousNames = list("previous_names", in.PreviousNames)
		d.Country = strings.ToUpper(squash(in.Country))
		if CountryName(d.Country) == "" {
			bad["country"] = "Please choose your country."
		}
	case StepContact:
		d.Email = text("email", in.Email, true)
		if d.Email != "" {
			if msg := CheckEmail(d.Email, shared); msg != "" {
				bad["email"] = msg
			}
		}
		d.OtherEmails = slices.DeleteFunc(list("other_emails", in.OtherEmails), func(e string) bool { return strings.EqualFold(e, d.Email) })
		for _, e := range d.OtherEmails {
			if msg := CheckEmail(e, shared); msg != "" {
				bad["other_emails"] = e + ": " + msg
			}
		}
		d.Phone = text("phone", in.Phone, false)
		if d.Phone != "" && !validPhone(d.Phone) {
			bad["phone"] = "Please enter only a phone number, for example +49 30 123456."
		}
	case StepAddress:
		d.Street = text("street", in.Street, false)
		d.City = text("city", in.City, false)
		d.State = text("state", in.State, false)
		d.PostalCode = text("postal_code", in.PostalCode, false)
		d.PreviousAddresses = list("previous_addresses", in.PreviousAddresses)
		d.BirthDate = text("birth_date", in.BirthDate, false)
		if d.BirthDate != "" && !validBirthDate(d.BirthDate) {
			bad["birth_date"] = "Please enter a date like 1990-04-23."
		}
	}
	return bad
}

// Complete reports whether every required field is filled in.
func (d Details) Complete() bool {
	return d.FirstName != "" && d.LastName != "" && d.Email != "" && CountryName(d.Country) != ""
}

// squash removes control characters and line breaks and joins runs of spaces.
// None of the fields may add lines to a letter or an email header. Accented
// letters get one fixed spelling, because devices disagree about them.
func squash(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			return ' '
		}
		if unicode.In(r, unicode.Cf) || r == utf8.RuneError {
			return -1
		}
		return r
	}, norm.NFC.String(s))
	return strings.Join(strings.Fields(s), " ")
}

// CheckEmail returns what is wrong with an address, or "". shared is Expunge's
// own address, which nobody can use for themselves.
func CheckEmail(addr, shared string) string {
	const wrong = "This is not a complete email address."
	a, err := mail.ParseAddress(addr)
	if err != nil || a.Address != addr || len(addr) > 254 || strings.ContainsAny(addr, " ,;<>\"()") {
		return wrong
	}
	if strings.ContainsFunc(addr, func(r rune) bool { return r > unicode.MaxASCII }) {
		return "Please use an address without special letters like ü. Many companies can't answer to those."
	}
	local, domain, _ := strings.Cut(addr, "@")
	if local == "" || !strings.Contains(strings.Trim(domain, "."), ".") {
		return wrong
	}
	if sharedLocal, sharedDomain, ok := strings.Cut(shared, "@"); ok {
		base, _, _ := strings.Cut(local, "+")
		if strings.EqualFold(base, sharedLocal) && strings.EqualFold(domain, sharedDomain) {
			return "This is Expunge's own address. Please enter yours."
		}
	}
	return ""
}

func validPhone(s string) bool {
	digits := 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case !strings.ContainsRune(" +-()/.", r):
			return false
		}
	}
	return digits >= 5 && digits <= 15
}

func validBirthDate(s string) bool {
	t, err := time.Parse(time.DateOnly, s)
	return err == nil && t.Year() >= 1900 && t.Before(time.Now())
}

// NormalEmail is the form in which two spellings of one address are equal.
func NormalEmail(addr string) string { return strings.ToLower(strings.TrimSpace(addr)) }

// SameName compares a typed name with the entered one, ignoring case and
// extra spaces.
func SameName(a, b string) bool { return strings.EqualFold(squash(a), squash(b)) }

// mask is what hides the rest of a value.
const mask = "•••"

// Masked returns the details as they are shown after submitting: enough for
// the person to recognise them, too little for someone who found the token.
func (d Details) Masked() Details {
	m := Details{
		FirstName: maskText(d.FirstName), LastName: maskText(d.LastName), Country: d.Country,
		Email: maskEmail(d.Email), Phone: maskEnd(d.Phone),
		Street: maskText(d.Street), City: maskText(d.City), State: maskText(d.State), PostalCode: maskText(d.PostalCode),
	}
	for _, v := range d.PreviousNames {
		m.PreviousNames = append(m.PreviousNames, maskText(v))
	}
	for _, v := range d.OtherEmails {
		m.OtherEmails = append(m.OtherEmails, maskEmail(v))
	}
	for _, v := range d.PreviousAddresses {
		m.PreviousAddresses = append(m.PreviousAddresses, maskText(v))
	}
	if d.BirthDate != "" {
		m.BirthDate = mask
	}
	return m
}

func maskText(s string) string {
	if s == "" {
		return ""
	}
	r, _ := utf8.DecodeRuneInString(s)
	return string(r) + mask
}

func maskEmail(s string) string {
	local, domain, ok := strings.Cut(s, "@")
	if !ok {
		return maskText(s)
	}
	tld := ""
	if i := strings.LastIndex(domain, "."); i >= 0 {
		tld = domain[i:]
	}
	return maskText(local) + "@" + maskText(domain) + tld
}

func maskEnd(s string) string {
	if len(s) < 6 {
		return maskText(s)
	}
	return mask + " " + s[len(s)-2:]
}
