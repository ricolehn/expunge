package results

import (
	"slices"
	"testing"

	"github.com/ricolehn/expunge/internal/store"
)

// Every group has to be in exactly one answer, or the numbers on the status
// page don't add up.
func TestAnswersCoverEveryGroup(t *testing.T) {
	var all []Group
	for _, a := range Answers {
		all = append(all, a.Groups()...)
		if a.Title(true) == "" || a.Title(false) == "" || a.Meaning(true) == "" || a.Meaning(false) == "" {
			t.Errorf("%s has no words", a)
		}
	}
	want := slices.Clone(Groups)
	slices.Sort(all)
	slices.Sort(want)
	if !slices.Equal(all, want) {
		t.Errorf("the answers consist of %v, want %v", all, want)
	}
	s := Section{Counts: map[Group]int{Deleted: 38, NoData: 36, Rejected: 8, NoResponse: 126, Skipped: 14, Open: 6, NotDelivered: 3}, Total: 231}
	sum := 0
	for _, a := range Answers {
		sum += s.Count(a)
	}
	if s.Count(Gone) != 74 || s.Count(Unclear) != 135 || sum != s.Total {
		t.Errorf("gone %d, unclear %d, together %d", s.Count(Gone), s.Count(Unclear), sum)
	}
}

// A test run has the same numbers as the example in the plan, and a short one
// has a bit of everything.
func TestPretend(t *testing.T) {
	list := func(n int) []store.Request {
		out := make([]store.Request, n)
		for i := range out {
			out[i] = store.Request{State: store.RequestSent, ResultURL: "https://real.example"}
		}
		return out
	}
	full := Summarize(Pretend(list(231), "/example"))
	for g, want := range map[Group]int{Deleted: 38, NoData: 36, Rejected: 8, NoResponse: 126, Skipped: 14, Open: 6, NotDelivered: 3} {
		if full.All.Counts[g] != want {
			t.Errorf("%s: %d, want %d", g, full.All.Counts[g], want)
		}
	}
	for g, items := range full.All.Items {
		for _, i := range items {
			if want := map[bool]string{true: "/example"}[g == Skipped]; i.URL != want {
				t.Fatalf("%s leads to %q", g, i.URL)
			}
		}
	}
	short := Summarize(Pretend(list(40), "/example"))
	for _, a := range Answers {
		if short.All.Count(a) == 0 {
			t.Errorf("a short test run has no example for %s", a)
		}
	}
	planned := []store.Request{{State: store.RequestPlanned}}
	if s := Summarize(Pretend(planned, "")); s.All.Total != 0 || s.Planned != 1 {
		t.Errorf("a company that nobody has written to has an answer: %+v", s.All)
	}
}
