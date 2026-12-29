package delistd

import (
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/letter"
	"github.com/ricolehn/expunge/internal/testmail"
)

var replies = []struct {
	name string
	body string
	want string // response type
}{
	{"deleted", "Dear Zoë,\n\nwe have deleted all your personal data from our systems.\n\nBest regards\nPrivacy team", TypeSuccess},
	{"deleted-de", "Sehr geehrte Frau Müller-Łukasz,\n\nwir haben Ihre personenbezogenen Daten gelöscht.\n\nMit freundlichen Grüßen\nDatenschutz", TypeSuccess},
	{"no-data", "Hello,\n\nwe do not hold any personal data about you.\n\nKind regards", TypeNoData},
	{"no-data-de", "Guten Tag,\n\nwir verarbeiten keine personenbezogenen Daten von Ihnen.\n\nMit freundlichen Grüßen", TypeNoData},
	{"rejected", "Hello,\n\nwe are unable to process your request, because we are required by law to keep this data.\n\nRegards", TypeRejected},
	{"form", "Hello,\n\nplease submit your request through our web form: https://www.acme.example/privacy-request-form\n\nRegards", TypeForm},
	{"confirm", "Hello,\n\nplease confirm your request by clicking this link: https://www.acme.example/confirm?token=abc123\n\nRegards", TypeConfirmation},
	{"received", "Hello,\n\nwe have received your request and will process it within 30 days.\n\nRegards", TypePending},
}

// Every answer must be read the same way with and without our letter quoted
// below it.
func TestReplyTypes(t *testing.T) {
	for _, quote := range []bool{false, true} {
		for _, country := range []string{"DE", "GB"} {
			name := "plain-" + country
			if quote {
				name = "quoted-" + country
			}
			t.Run(name, func(t *testing.T) {
				f := start(t)
				f.setup.Letter = letter.Letter{Country: country, Tag: tag, SignedAt: signedAt}.Template()
				f.setup.Person.Country = country
				f.write()
				m := f.send("acme")
				for _, r := range replies {
					f.mail.Reply(m, testmail.Reply{From: "Acme Privacy <privacy@acme.example>", Subject: "Your message " + r.name, Body: r.body, Quote: quote, Folder: folder})
				}
				f.must(f.run.Monitor(t.Context(), 7, nil))
				got := map[string]Response{}
				for _, r := range f.report("acme").Responses {
					got[r.Subject] = r
				}
				for _, r := range replies {
					g, ok := got["Your message "+r.name]
					if !ok {
						t.Errorf("%s: not recorded", r.name)
						continue
					}
					if g.Type != r.want || (g.NeedsReview && (r.want == TypeSuccess || r.want == TypeNoData || r.want == TypeRejected)) {
						t.Errorf("%s: %s (needs review: %v), want %s", r.name, g.Type, g.NeedsReview, r.want)
					}
				}
			})
		}
	}
}

func TestBounce(t *testing.T) {
	f := start(t)
	f.mail.OnSend(func(m testmail.Email) { go f.mail.Bounce(m) })
	m := f.send("acme")
	for f.mail.Count(testmail.Inbox) == 0 {
		time.Sleep(time.Millisecond)
	}
	f.mail.Deliver(folder, f.mail.Raw(testmail.Inbox)[0])
	f.must(f.run.Monitor(t.Context(), 7, nil))
	rs := f.report("acme").Responses
	if len(rs) != 1 || rs[0].Type != TypeBounced {
		t.Errorf("after a bounce of %s: %+v", m.MessageID, rs)
	}
}

// Anyone can write "your data was deleted" in the name of a broker. Without a
// passing check of the sender it must be marked for review.
func TestForgedAnswerIsMarked(t *testing.T) {
	f := start(t)
	m := f.send("acme")
	f.mail.Reply(m, testmail.Reply{From: "privacy@acme.example", Body: "We have deleted all your personal data.", NoThread: true, Unsigned: true, Folder: folder})
	f.must(f.run.Monitor(t.Context(), 7, nil))
	rs := f.report("acme").Responses
	if len(rs) != 1 || rs[0].Type != TypeSuccess || !rs[0].NeedsReview {
		t.Errorf("a forged answer was recorded as %+v", rs)
	}
}

// Reading the folder again must not record a reply twice.
func TestMonitorTwice(t *testing.T) {
	f := start(t)
	m := f.send("acme")
	f.mail.Reply(m, testmail.Reply{From: "privacy@acme.example", Body: "We have deleted all your personal data.", Folder: folder})
	f.must(f.run.Monitor(t.Context(), 7, nil))
	f.must(f.run.Monitor(t.Context(), 7, nil))
	if rs := f.report("acme").Responses; len(rs) != 1 {
		t.Errorf("%d replies, want 1: %+v", len(rs), rs)
	}
}

// A helpdesk answers from its own domain but keeps the thread.
func TestAnswerFromAnotherDomain(t *testing.T) {
	f := start(t)
	m := f.send("acme")
	f.mail.Reply(m, testmail.Reply{From: "support@acme.zendesk.example", Body: "We have deleted all your personal data.", Folder: folder})
	f.must(f.run.Monitor(t.Context(), 7, nil))
	rs := f.report("acme").Responses
	if len(rs) != 1 || rs[0].Type != TypeSuccess || rs[0].NeedsReview {
		t.Errorf("recorded as %+v", rs)
	}
}

// A link that can't be opened leaves the broker waiting, and the command may
// or may not fail. Expunge counts the attempts itself.
func TestConfirmationLinkThatDoesNotOpen(t *testing.T) {
	f := start(t)
	m := f.send("acme")
	f.mail.Reply(m, testmail.Reply{From: "privacy@acme.example", Folder: folder,
		Body: "Please confirm your request by clicking this link: https://www.acme.example/confirm?token=abc123"})
	f.must(f.run.Monitor(t.Context(), 7, nil))
	b := f.report("acme")
	if len(b.Responses) != 1 || b.Responses[0].ConfirmURL != "https://www.acme.example/confirm?token=abc123" {
		t.Fatalf("recorded as %+v", b)
	}
	err := f.run.Confirm(t.Context(), "acme")
	b = f.report("acme")
	t.Logf("command: %v, status after it: %q", err, b.PipelineStatus)
	if b.PipelineStatus == LinkAccepted {
		t.Error("a link that can't be opened counts as accepted")
	}
}

// An answer that says nothing must never count as a result because of the
// letter quoted below it.
func TestQuotedLetterIsNoAnswer(t *testing.T) {
	bodies := map[string]string{
		"empty":     "",
		"thanks":    "Thank you for contacting us.",
		"danke":     "Vielen Dank für Ihre Nachricht.",
		"merci":     "Merci pour votre message.",
		"holiday":   "I am out of office until Monday.",
		"forwarded": "I forwarded this to my colleague.",
	}
	for _, country := range []string{"DE", "GB"} {
		t.Run(country, func(t *testing.T) {
			f := start(t)
			f.setup.Letter = letter.Letter{Country: country, Tag: tag, SignedAt: signedAt}.Template()
			f.setup.Person.Country = country
			f.write()
			m := f.send("acme")
			for name, body := range bodies {
				f.mail.Reply(m, testmail.Reply{From: "privacy@acme.example", Subject: "Your message " + name, Body: body, Quote: true, Folder: folder})
				f.mail.Reply(m, testmail.Reply{From: "privacy@acme.example", Subject: "Re: " + m.Subject + " " + name, Body: body, Quote: true, Folder: folder})
				// some mail programs quote without marks
				f.mail.Reply(m, testmail.Reply{From: "privacy@acme.example", Subject: "Unmarked " + name, Body: body + "\n\n" + m.Text, Folder: folder})
			}
			f.must(f.run.Monitor(t.Context(), 7, nil))
			rs := f.report("acme").Responses
			if len(rs) != 3*len(bodies) {
				t.Errorf("%d replies recorded, want %d", len(rs), 3*len(bodies))
			}
			for _, r := range rs {
				t.Logf("%-70s %s review=%v form=%s confirm=%s", r.Subject, r.Type, r.NeedsReview, r.FormURL, r.ConfirmURL)
				switch r.Type {
				case TypeSuccess, TypeNoData, TypeRejected, TypeForm, TypeConfirmation, TypeBounced:
					t.Errorf("%s: read as %s", r.Subject, r.Type)
				}
			}
		})
	}
}
