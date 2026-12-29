package results

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/ricolehn/expunge/internal/delistd"
	"github.com/ricolehn/expunge/internal/store"
)

func reply(kind string, day int) delistd.Response {
	return delistd.Response{Type: kind, ReceivedAt: time.Date(2027, 1, day, 0, 0, 0, 0, time.UTC)}
}

func unsure(r delistd.Response) delistd.Response { r.NeedsReview = true; return r }

func link(url string, day int) delistd.Response {
	r := reply(delistd.TypeConfirmation, day)
	r.ConfirmURL = url
	return r
}

func form(url string, day int) delistd.Response {
	r := reply(delistd.TypeForm, day)
	r.FormURL = url
	return r
}

func TestJudge(t *testing.T) {
	const url = "https://acme.example/confirm/1"
	sent := store.Request{State: store.RequestSent, OptOutURL: "https://acme.example/opt-out", Website: "https://acme.example"}
	with := func(link string, state store.LinkState) store.Request {
		q := sent
		q.LinkURL, q.LinkState = link, state
		return q
	}
	for _, tt := range []struct {
		name    string
		q       store.Request
		status  string
		replies []delistd.Response
		want    Group
		url     string
	}{
		{"nothing came", sent, "awaiting_response", nil, NoResponse, ""},
		{"deleted", sent, "", []delistd.Response{reply(delistd.TypeSuccess, 2)}, Deleted, ""},
		{"no data", sent, "", []delistd.Response{reply(delistd.TypeNoData, 2)}, NoData, ""},
		{"refused", sent, "", []delistd.Response{reply(delistd.TypeRejected, 2)}, Rejected, ""},

		// the plan's explicit warning
		{"link accepted, nothing else", with(url, store.LinkAccepted), "confirmed", []delistd.Response{link(url, 2)}, Open, ""},
		{"status confirmed without a reply", sent, "confirmed", nil, NoResponse, ""},
		{"deleted, but marked for review", sent, "confirmed", []delistd.Response{unsure(reply(delistd.TypeSuccess, 2))}, Open, ""},
		{"no data, but marked for review", sent, "", []delistd.Response{unsure(reply(delistd.TypeNoData, 2))}, Open, ""},
		{"refused, but marked for review", sent, "", []delistd.Response{unsure(reply(delistd.TypeRejected, 2))}, Open, ""},

		{"link accepted, then deleted", with(url, store.LinkAccepted), "", []delistd.Response{link(url, 2), reply(delistd.TypeSuccess, 3)}, Deleted, ""},
		{"received first, then deleted", sent, "", []delistd.Response{reply(delistd.TypePending, 2), reply(delistd.TypeSuccess, 3)}, Deleted, ""},
		{"deleted, then a survey", sent, "", []delistd.Response{reply(delistd.TypeSuccess, 2), reply("unknown", 3)}, Deleted, ""},
		{"refused, then deleted", sent, "", []delistd.Response{reply(delistd.TypeSuccess, 5), reply(delistd.TypeRejected, 2)}, Deleted, ""},
		{"deleted, then refused", sent, "", []delistd.Response{reply(delistd.TypeSuccess, 2), reply(delistd.TypeRejected, 5)}, Rejected, ""},
		{"deleted, then nothing left", sent, "", []delistd.Response{reply(delistd.TypeSuccess, 2), reply(delistd.TypeNoData, 5)}, Deleted, ""},
		{"nothing, then something and deleted", sent, "", []delistd.Response{reply(delistd.TypeNoData, 2), reply(delistd.TypeSuccess, 5)}, Deleted, ""},

		{"web form", sent, "", []delistd.Response{form("https://acme.example/form", 2)}, Skipped, "https://acme.example/form"},
		{"web form without a link", sent, "", []delistd.Response{form("", 2)}, Skipped, "https://acme.example/opt-out"},
		{"form after an unclear mail", sent, "", []delistd.Response{form("https://acme.example/form", 2), reply("unknown", 3)}, Skipped, "https://acme.example/form"},
		{"form, then deleted", sent, "", []delistd.Response{form("https://acme.example/form", 2), reply(delistd.TypeSuccess, 3)}, Deleted, ""},
		{"web form with a script", sent, "", []delistd.Response{form("javascript:alert(1)", 2)}, Skipped, "https://acme.example/opt-out"},
		{"web form without a website", sent, "", []delistd.Response{form("https:alert(1)", 2)}, Skipped, "https://acme.example/opt-out"},
		{"no usable link at all", store.Request{State: store.RequestSent, Website: "data:text/html,x"}, "", []delistd.Response{form("//acme.example", 2)}, Skipped, ""},
		{"wants an ID", sent, "", []delistd.Response{link("", 2)}, Skipped, "https://acme.example/opt-out"},
		{"link failed", with(url, store.LinkFailed), "", []delistd.Response{link(url, 2)}, Skipped, url},
		{"link not tried yet", with(url, store.LinkNew), "", []delistd.Response{link(url, 2)}, Open, ""},
		{"old link failed, new one came", with(url, store.LinkFailed), "", []delistd.Response{link(url, 2), link(url+"2", 3)}, Open, ""},

		{"only received", sent, "", []delistd.Response{reply(delistd.TypePending, 2)}, Open, ""},
		{"not understood", sent, "", []delistd.Response{reply("unknown", 2)}, Open, ""},
		{"a type added later", sent, "", []delistd.Response{reply("something_new", 2)}, Open, ""},

		{"bounced", sent, "", []delistd.Response{reply(delistd.TypeBounced, 2)}, NotDelivered, ""},
		{"bounced for one, answered by another", sent, "", []delistd.Response{reply(delistd.TypeBounced, 2), reply(delistd.TypeSuccess, 3)}, Deleted, ""},
		{"never accepted", store.Request{State: store.RequestFailed}, "", nil, NotDelivered, ""},
		{"nobody knows if it went out", store.Request{State: store.RequestUnconfirmed}, "", nil, Open, ""},
		{"it did go out", store.Request{State: store.RequestUnconfirmed}, "", []delistd.Response{reply(delistd.TypeSuccess, 2)}, Deleted, ""},
	} {
		got := Judge(tt.q, delistd.BrokerReport{PipelineStatus: tt.status, Responses: tt.replies})
		if got.Group != tt.want || got.URL != tt.url {
			t.Errorf("%s: %s %q, want %s %q", tt.name, got.Group, got.URL, tt.want, tt.url)
		}
	}
}

func TestLink(t *testing.T) {
	if got := Link(delistd.BrokerReport{Responses: []delistd.Response{link("new", 5), link("old", 2), link("", 9)}}); got != "new" {
		t.Errorf("newest link %q", got)
	}
}

// The groups always add up, whatever the replies were.
func TestSummaryAddsUp(t *testing.T) {
	kinds := []string{"success", "no_data_held", "rejected", "form_required", "confirmation_required", "pending", "bounced", "unknown", "new_kind"}
	states := []store.RequestState{store.RequestPlanned, store.RequestSending, store.RequestSent, store.RequestSent, store.RequestSent, store.RequestUnconfirmed, store.RequestFailed}
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		var requests []store.Request
		contacted, us := 0, 0
		for range rnd.IntN(300) {
			q := store.Request{State: states[rnd.IntN(len(states))], US: rnd.IntN(3) == 0, LinkState: []store.LinkState{"", "new", "accepted", "failed"}[rnd.IntN(4)]}
			var b delistd.BrokerReport
			for range rnd.IntN(4) {
				r := reply(kinds[rnd.IntN(len(kinds))], 1+rnd.IntN(28))
				r.NeedsReview = rnd.IntN(4) == 0
				b.Responses = append(b.Responses, r)
			}
			if rnd.IntN(5) > 0 {
				q.Result = string(Judge(q, b).Group)
			}
			if q.State != store.RequestPlanned && q.State != store.RequestSending {
				contacted++
				if q.US {
					us++
				}
			}
			requests = append(requests, q)
		}
		s := Summarize(requests)
		for name, section := range map[string]Section{"all": s.All, "Europe": s.Europe, "US": s.US} {
			sum := 0
			for _, g := range Groups {
				sum += section.Counts[g]
				if len(section.Items[g]) != section.Counts[g] {
					t.Fatalf("%s: %d %s listed, %d counted", name, len(section.Items[g]), g, section.Counts[g])
				}
			}
			if sum != section.Total {
				t.Fatalf("%s: the groups add up to %d of %d", name, sum, section.Total)
			}
		}
		if s.All.Total != contacted || s.US.Total != us || s.Europe.Total != contacted-us || s.Planned != len(requests)-contacted {
			t.Fatalf("counted %d (%d US), want %d (%d US)", s.All.Total, s.US.Total, contacted, us)
		}
		c := s.Totals()
		if c.Contacted != c.Deleted+c.NoData+c.Rejected+c.NoResponse+c.Skipped+c.Open+c.NotDelivered {
			t.Fatalf("totals don't add up: %+v", c)
		}
	}
}

func TestSettled(t *testing.T) {
	sent := func(g Group) store.Request { return store.Request{State: store.RequestSent, Result: string(g)} }
	if s := Summarize([]store.Request{sent(Deleted), sent(Skipped), sent(Rejected), {State: store.RequestFailed}}); !s.Settled {
		t.Error("every broker has a final result, but it isn't settled")
	}
	for _, q := range []store.Request{sent(Open), sent(NoResponse), sent(""), {State: store.RequestPlanned}} {
		if s := Summarize([]store.Request{sent(Deleted), q}); s.Settled {
			t.Errorf("settled with %+v", q)
		}
	}
}
