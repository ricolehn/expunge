package config

import (
	"math"
	"time"
)

// Quota is how many emails to companies may go out in any 24 hours.
type Quota struct {
	PerPerson int
	Active    int       // how many people share the total
	Fixed     int       // the total from the settings, 0 lets it rise by itself
	Since     time.Time // when the first request went out, zero before that
}

const week = 7 * 24 * time.Hour

// warmUp is the total in the first weeks. An account that suddenly sends
// hundreds of similar emails may be blocked. The last number stays.
var warmUp = [...]int{50, 100, 200, 400}

// Quota returns the limits; since is when the first request went out.
func (c *Config) Quota(since time.Time) Quota {
	return Quota{PerPerson: c.DailyPerUser, Active: c.MaxActive, Fixed: c.DailyTotal, Since: since}
}

// Week counts the weeks of the warm-up from 1 on. It stays at the last one.
func (q Quota) Week(t time.Time) int {
	if q.Since.IsZero() || t.Before(q.Since) {
		return 1
	}
	return min(int(t.Sub(q.Since)/week)+1, len(warmUp))
}

// Total is the limit for everybody together.
func (q Quota) Total(t time.Time) int {
	if q.Fixed > 0 {
		return q.Fixed
	}
	return warmUp[q.Week(t)-1]
}

// Next says when the total rises, and to how much. It is zero if it doesn't.
func (q Quota) Next(t time.Time) (time.Time, int) {
	w := q.Week(t)
	if q.Fixed > 0 || q.Since.IsZero() || w == len(warmUp) {
		return time.Time{}, 0
	}
	return q.Since.Add(time.Duration(w) * week), warmUp[w]
}

// Days is how long it takes to send n emails for one person if every place is
// taken, starting at from.
func (q Quota) Days(n int, from time.Time) int {
	if q.Since.IsZero() {
		q.Since = from
	}
	for d := 0; ; d++ {
		at := from.Add(time.Duration(d) * 24 * time.Hour)
		share := min(q.PerPerson, max(1, q.Total(at)/max(1, q.Active)))
		if q.Fixed > 0 || q.Week(at) == len(warmUp) {
			return max(1, d+int(math.Ceil(float64(n)/float64(share)))) // it stays the same from here on
		}
		if n -= share; n <= 0 {
			return d + 1
		}
	}
}
