package results

import "github.com/ricolehn/expunge/internal/store"

// pretended are the shares of the example in the project's plan, in the order
// of Groups.
var pretended = [...]int{38, 36, 8, 126, 14, 6, 3}

// Pretend makes up answers for a test run, so that people see what a real
// result looks like. They are never stored. url is where the links of skipped
// companies lead: to a page that says it's an example, because nobody should
// send a real company something after a test.
func Pretend(requests []store.Request, url string) []store.Request {
	total := 0
	for _, n := range pretended {
		total += n
	}
	out := make([]store.Request, len(requests))
	for i, q := range requests {
		// 89 has no common factor with the total, so every part of the list
		// has a bit of everything.
		at := i * 89 % total
		for g, n := range pretended {
			if at -= n; at < 0 {
				q.Result, q.ResultURL = string(Groups[g]), ""
				break
			}
		}
		if q.Result == string(Skipped) {
			q.ResultURL = url
		}
		out[i] = q
	}
	return out
}
