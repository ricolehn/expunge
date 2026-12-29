package results

// Answer puts the groups together to answer the only question most people
// have: is my data gone?
type Answer string

// The answers, in the order in which they are shown.
const (
	Gone    Answer = "gone"    // deleted, or never there
	Yours   Answer = "yours"   // the person can go on alone
	Refused Answer = "refused" // they said no
	Unclear Answer = "unclear" // nobody knows
)

// Answers lists them in the order in which they are shown.
var Answers = []Answer{Gone, Yours, Refused, Unclear}

// Groups are the groups an answer consists of.
func (a Answer) Groups() []Group {
	switch a {
	case Gone:
		return []Group{Deleted, NoData}
	case Yours:
		return []Group{Skipped}
	case Refused:
		return []Group{Rejected}
	case Unclear:
		return []Group{NoResponse, Open, NotDelivered}
	}
	return nil
}

// Title is the answer in a few words. While a run goes on, silence only means
// that a company hasn't answered yet.
func (a Answer) Title(final bool) string {
	switch a {
	case Gone:
		return "They say your data is gone"
	case Yours:
		return "They want something from you"
	case Refused:
		return "They said no"
	case Unclear:
		if final {
			return "No clear answer"
		}
		return "No clear answer yet"
	}
	return ""
}

// Meaning explains it in one or two sentences.
func (a Answer) Meaning(final bool) string {
	switch a {
	case Gone:
		return "These companies deleted your data or had nothing about you. Expunge can't check whether it's true."
	case Yours:
		return "Expunge can't do these for you: the company wants a web form, a phone code or an ID. You can do them yourself if you want."
	case Refused:
		return "These companies refuse to delete your data."
	case Unclear:
		if final {
			return "Many companies never answer, so a high number here is normal."
		}
		return "Companies have one month to answer, so this gets smaller over time."
	}
	return ""
}

// Count adds up the companies of an answer.
func (s Section) Count(a Answer) int {
	n := 0
	for _, g := range a.Groups() {
		n += s.Counts[g]
	}
	return n
}
