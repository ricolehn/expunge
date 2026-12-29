// Package letter writes the request the brokers receive.
package letter

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/ricolehn/expunge/internal/person"
)

// Authorization is the sentence every person signs. The letter quotes it.
const Authorization = "I authorize Expunge to ask data brokers on my behalf to delete my personal data, to object to its use, and to read their answers."

// refPrefix marks the reference in subjects and letters.
const refPrefix = "XP-"

// Reference is the code that ties an answer to a person.
func Reference(tag string) string { return refPrefix + strings.ToUpper(tag) }

// Letter is what the text depends on besides Delistd's own template fields.
type Letter struct {
	Country  string // ISO code of the person's country
	Tag      string
	SignedAt time.Time
	// Marks tell companies apart that answer from the same domain. The
	// reference in the letter to a company with this name ends with the number.
	Marks map[string]int
}

// reference is the same in every letter to one company.
func (l Letter) reference() string {
	var b strings.Builder
	b.WriteString(Reference(l.Tag))
	word := "if"
	for _, name := range slices.Sorted(maps.Keys(l.Marks)) {
		fmt.Fprintf(&b, "{{%s eq .BrokerName %q}}-%d", word, name, l.Marks[name])
		word = "else if"
	}
	if len(l.Marks) > 0 {
		b.WriteString("{{end}}")
	}
	return b.String()
}

// Template returns Delistd's custom template for one person. The fields in
// braces are filled in by Delistd for each broker.
//
// Brokers quote this letter in their answers and Delistd classifies the whole
// answer, so the wording avoids what would look like a broker's own words, for
// example a request to confirm or verify something. The tests send quoted
// letters through the real program to check that.
func (l Letter) Template() string {
	law := eu
	if l.Country == "GB" {
		law = uk
	}
	return strings.NewReplacer(
		"%REF%", l.reference(),
		"%SIGNED%", l.SignedAt.Local().Format("2 January 2006"),
		"%AUTHORIZATION%", Authorization,
		"%DETAILS%", details,
	).Replace(law)
}

// Show returns the email one company gets, so that people can read it before
// they sign. replyTo is the address answers go to. Delistd fills in the real
// ones; a test makes sure that both come out the same.
func (l Letter) Show(d person.Details, replyTo, company string) (subject, body string, err error) {
	t, err := template.New("letter").Option("missingkey=error").Parse(l.Template())
	if err != nil {
		return "", "", err
	}
	var out strings.Builder
	err = t.Execute(&out, map[string]string{
		"BrokerName": company, "Email": replyTo, "FullName": d.FullName(), "OtherNames": strings.Join(d.PreviousNames, ", "),
		"OtherEmails": strings.Join(d.Emails(), ", "), "Phone": d.Phone, "Address": d.Street, "City": d.City, "State": d.State,
		"ZipCode": d.PostalCode, "Country": person.CountryName(d.Country), "OtherAddresses": strings.Join(d.PreviousAddresses, "; "),
		"DateOfBirth": d.BirthDate,
	})
	if err != nil {
		return "", "", err
	}
	subject, body, _ = strings.Cut(strings.TrimPrefix(out.String(), "Subject: "), "\n")
	return subject, body, nil
}

const details = `- Name: {{.FullName}}
{{- if .OtherNames}}
- Also known as: {{.OtherNames}}
{{- end}}
- Email: {{.OtherEmails}}
{{- if .Phone}}
- Phone: {{.Phone}}
{{- end}}
{{- if .Address}}
- Street address: {{.Address}}
{{- end}}
{{- if .City}}
- City: {{.City}}
{{- end}}
{{- if .State}}
- State or province: {{.State}}
{{- end}}
{{- if .ZipCode}}
- Postal code: {{.ZipCode}}
{{- end}}
- Country: {{.Country}}
{{- if .OtherAddresses}}
- Previous addresses: {{.OtherAddresses}}
{{- end}}
{{- if .DateOfBirth}}
- Date of birth: {{.DateOfBirth}}
{{- end}}`

const eu = `Subject: Erasure request for {{.FullName}} [%REF%]
Dear {{.BrokerName}} privacy team,

Expunge is writing on behalf of {{.FullName}}, who signed this authorization on %SIGNED%: "%AUTHORIZATION%"

Under Article 17 of the General Data Protection Regulation (GDPR), the right to erasure, we ask you to delete all personal data you hold about {{.FullName}}.

DETAILS TO FIND THE RECORDS
%DETAILS%

Please use these details only to handle this request.

WHAT WE ASK YOU TO DO
1. Delete all personal data about {{.FullName}} from your databases.
2. Under Article 19, unless this proves impossible or involves disproportionate effort, communicate the erasure to each recipient to whom you have disclosed the data, including data broker networks and partners.
3. Confirm the deletion in writing.

{{.FullName}} also objects, under Article 21, to the processing of their personal data, including any processing for direct marketing and related profiling, and any selling, licensing or sharing of the data for the marketing of others. Under Article 21(3) the data must no longer be processed for those purposes, and Article 17(1)(c) then requires its erasure. Any consent given earlier is withdrawn.

Erasure is not absolute. If you rely on an exception in Article 17(3), or an exemption in national law, to keep any of the data, please tell us which provision you rely on, what categories of data you are keeping and for how long, and erase the rest.

Article 12(3) requires you to answer without undue delay and within one month of receiving this request.

Please answer to {{.Email}} and keep the reference %REF%, so that your answer reaches the right person.

Kind regards,
Expunge, on behalf of {{.FullName}}
`

const uk = `Subject: Erasure request for {{.FullName}} [%REF%]
Dear {{.BrokerName}} privacy team,

Expunge is writing on behalf of {{.FullName}}, who lives in the United Kingdom and signed this authorization on %SIGNED%: "%AUTHORIZATION%"

Under Article 17 of the UK General Data Protection Regulation (UK GDPR), read with the Data Protection Act 2018, we ask you to erase all personal data you hold about {{.FullName}} without undue delay. If your processing is also subject to the EU General Data Protection Regulation (Regulation (EU) 2016/679), please treat this as a request under the same Articles of that Regulation.

DETAILS TO FIND THE RECORDS
%DETAILS%

Please use these details only to handle this request.

WHAT WE ASK YOU TO DO
1. Delete all personal data about {{.FullName}} from your databases.
2. Under Article 19, unless this proves impossible or involves disproportionate effort, communicate the erasure to each recipient to whom you have disclosed the data, including data broker networks and partners.
3. Confirm the deletion in writing.

{{.FullName}} also objects, under Article 21, to the processing of their personal data, including any processing for direct marketing and related profiling, and any selling, licensing or sharing of the data for the marketing of others. Under Article 21(3) the data must no longer be processed for those purposes, and Article 17(1)(c) then requires its erasure. Any consent given earlier is withdrawn. If you keep a suppression record, as ICO guidance recommends, keep only the minimum needed to make sure the data is not collected or added again, and use it for no other purpose.

Erasure is not absolute. If you rely on an exception in Article 17(3), or an exemption in national law, to keep any of the data, please tell us which provision you rely on, what categories of data you are keeping and for how long, and erase the rest.

Under Articles 12(3) and 12A of the UK GDPR, please tell us what action you have taken without undue delay and in any event within one month.

Please answer to {{.Email}} and keep the reference %REF%, so that your answer reaches the right person.

Kind regards,
Expunge, on behalf of {{.FullName}}
`
