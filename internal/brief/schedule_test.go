package brief_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/agent-fox-dev/outpost/internal/brief"
)

// zones are the time zones the schedule is drawn in.
var zones = []string{"UTC", "Europe/Berlin", "America/New_York", "Asia/Kolkata"}

// dstDays are days around which a zone changes its clocks, as UTC dates:
// Europe's spring and autumn changes and America's of 2026.
var dstDays = []string{"2026-03-28", "2026-10-24", "2026-03-07", "2026-10-31", "2026-06-10"}

// instant is the reference brief instant of the local date in loc: the
// first instant whose wall clock there is the date at hh:mm, scanning the
// two hours before time.Date's answer; time.Date's answer when none is
// (a time a daylight-saving change skips).
func instant(y int, m time.Month, d, hh, mm int, loc *time.Location) time.Time {
	at := time.Date(y, m, d, hh, mm, 0, 0, loc)
	for u := at.Add(-2 * time.Hour); !u.After(at); u = u.Add(time.Minute) {
		l := u.In(loc)
		if l.Year() == y && l.Month() == m && l.Day() == d && l.Hour() == hh && l.Minute() == mm {
			return u
		}
	}
	return at
}

// wantDue is the reference: the brief is due at now when now is at or
// after the instant of now's local day and nothing was sent that local
// day.
func wantDue(hh, mm int, loc *time.Location, last, now time.Time) bool {
	l := now.In(loc)
	at := instant(l.Year(), l.Month(), l.Day(), hh, mm, loc)
	ll := last.In(loc)
	sameDay := ll.Year() == l.Year() && ll.Month() == l.Month() && ll.Day() == l.Day()
	return !now.Before(at) && last.Before(at) && !sameDay
}

func TestBrief_Due(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		hh := rapid.IntRange(0, 23).Draw(rt, "hour")
		mm := rapid.SampledFrom([]int{0, 1, 15, 30, 59}).Draw(rt, "minute")
		zone := rapid.SampledFrom(zones).Draw(rt, "zone")
		loc, err := time.LoadLocation(zone)
		if err != nil {
			rt.Fatal(err)
		}
		day, _ := time.Parse("2006-01-02", rapid.SampledFrom(dstDays).Draw(rt, "day"))
		offsets := rapid.SliceOfN(rapid.IntRange(0, 72*60), 1, 80).Draw(rt, "ticks")
		slices.Sort(offsets)
		var last time.Time
		if rapid.Bool().Draw(rt, "sent before") {
			last = day.Add(-time.Duration(rapid.IntRange(1, 48*60).Draw(rt, "sent minutes before")) * time.Minute)
		}
		s := brief.Settings{Time: fmt.Sprintf("%02d:%02d", hh, mm), TZ: zone}
		for _, o := range offsets {
			now := day.Add(time.Duration(o) * time.Minute)
			got, want := brief.Due(s, last, now), wantDue(hh, mm, loc, last, now)
			if got != want {
				rt.Fatalf("Due(%s %s, last %s, now %s) = %v, want %v", s.Time, zone, last, now, got, want)
			}
			if got {
				last = now
			}
		}
	})

	// Europe/Berlin skips 02:00 to 03:00 on 2026-03-29: 02:30 is due from
	// 03:30 local, 01:30 UTC. On 2026-10-25 it repeats 02:00 to 03:00:
	// 02:30 is due once, at the first, 00:30 UTC.
	s := brief.Settings{Time: "02:30", TZ: "Europe/Berlin"}
	utc := func(v string) time.Time {
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	if brief.Due(s, time.Time{}, utc("2026-03-29T01:29:00Z")) || !brief.Due(s, time.Time{}, utc("2026-03-29T01:30:00Z")) {
		t.Fatal("the skipped 02:30 is not due from 03:30 local")
	}
	if brief.Due(s, time.Time{}, utc("2026-10-25T00:29:00Z")) || !brief.Due(s, time.Time{}, utc("2026-10-25T00:30:00Z")) {
		t.Fatal("the repeated 02:30 is not due at its first occurrence")
	}
	if brief.Due(s, utc("2026-10-25T00:30:00Z"), utc("2026-10-25T01:30:00Z")) {
		t.Fatal("the repeated 02:30 is due twice")
	}
	if brief.Due(brief.Settings{}, time.Time{}, utc("2026-10-25T12:00:00Z")) {
		t.Fatal("a brief with no time is due")
	}
}

func TestBrief_DueOncePerDay(t *testing.T) {
	t.Parallel()
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	sent := time.Date(2026, 12, 22, 8, 30, 0, 0, berlin)
	later := brief.Settings{Time: "20:00", TZ: "Europe/Berlin"}
	if brief.Due(later, sent, time.Date(2026, 12, 22, 20, 0, 0, 0, berlin)) {
		t.Fatal("a brief moved later in the day is sent a second time that day")
	}
	if !brief.Due(later, sent, time.Date(2026, 12, 23, 20, 0, 0, 0, berlin)) {
		t.Fatal("a brief moved later is not sent the next day")
	}
	if brief.Due(brief.Settings{Time: "20:00", TZ: "Asia/Kolkata"}, sent, time.Date(2026, 12, 22, 20, 0, 0, 0, berlin)) {
		t.Fatal("a brief moved to a later zone is sent a second time that local day")
	}
}
