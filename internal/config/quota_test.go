package config

import (
	"testing"
	"time"
)

func TestWarmUp(t *testing.T) {
	first := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	auto := Quota{PerPerson: 200, Active: 2}
	if auto.Total(first) != 50 || auto.Week(first) != 1 {
		t.Error("before the first request there is no limit of 50")
	}
	auto.Since = first
	for _, c := range []struct {
		day, week, total int
		next             int
	}{{-1, 1, 50, 100}, {0, 1, 50, 100}, {6, 1, 50, 100}, {7, 2, 100, 200}, {13, 2, 100, 200}, {14, 3, 200, 400}, {20, 3, 200, 400}, {21, 4, 400, 0}, {500, 4, 400, 0}} {
		at := first.AddDate(0, 0, c.day)
		when, next := auto.Next(at)
		if auto.Week(at) != c.week || auto.Total(at) != c.total || next != c.next || (next > 0) != when.After(at) {
			t.Errorf("day %d: week %d, %d a day, then %d from %s", c.day, auto.Week(at), auto.Total(at), next, when)
		}
	}
	if fixed := (Quota{PerPerson: 200, Active: 2, Fixed: 150, Since: first}); fixed.Total(first) != 150 || fixed.Total(first.AddDate(1, 0, 0)) != 150 {
		t.Error("a fixed total doesn't stay")
	}
}

func TestDays(t *testing.T) {
	now := time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct{ fixed, active, weeks, n, want int }{
		{400, 2, 0, 200, 1}, {400, 2, 0, 231, 2}, {400, 2, 0, 795, 4}, {400, 2, 0, 821, 5}, {50, 1, 0, 231, 5}, {50, 1, 0, 795, 16}, {50, 2, 0, 1, 1}, {50, 2, 0, 0, 1}, {1, 2, 0, 3, 3},
		// 7 x 25, then 50 a day
		{0, 2, 0, 175, 7}, {0, 2, 0, 176, 8}, {0, 2, 0, 231, 9},
		// alone: 7 x 50, 7 x 100, then 200 a day
		{0, 1, 0, 231, 5}, {0, 1, 0, 351, 8}, {0, 1, 0, 1050, 14}, {0, 1, 0, 1051, 15}, {0, 1, 0, 2451, 22},
		{0, 2, 3, 231, 2}, {0, 2, 3, 795, 4}, {0, 2, 100, 795, 4},
	} {
		q := Quota{PerPerson: 200, Active: c.active, Fixed: c.fixed}
		if c.weeks > 0 {
			q.Since = now.Add(-time.Duration(c.weeks) * week)
		}
		if got := q.Days(c.n, now); got != c.want {
			t.Errorf("%d emails with %+v take %d days, want %d", c.n, c, got, c.want)
		}
	}
}
