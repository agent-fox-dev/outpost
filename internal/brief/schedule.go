package brief

import (
	"time"
)

// Settings are a member's brief: the local time HH:MM, "" while it is
// off, and the time zone, UTC when "".
type Settings struct {
	Time string `json:"time"`
	TZ   string `json:"tz"`
}

// location is the settings' time zone, UTC for none or one unknown.
func (s Settings) location() *time.Location {
	if s.TZ == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return time.UTC
	}
	return loc
}

// clockOf parses HH:MM.
func clockOf(v string) (int, int, bool) {
	if len(v) != 5 || v[2] != ':' {
		return 0, 0, false
	}
	digit := func(b byte) (int, bool) { return int(b - '0'), b >= '0' && b <= '9' }
	h1, ok1 := digit(v[0])
	h2, ok2 := digit(v[1])
	m1, ok3 := digit(v[3])
	m2, ok4 := digit(v[4])
	hh, mm := h1*10+h2, m1*10+m2
	if !ok1 || !ok2 || !ok3 || !ok4 || hh > 23 || mm > 59 {
		return 0, 0, false
	}
	return hh, mm, true
}

// Instant is the brief's instant on the local date of now: the time on
// that date in the zone. A time a daylight-saving change skips moves
// forward by the gap, as time.Date does; a time it repeats is its first
// occurrence, where time.Date gives the second.
func Instant(s Settings, now time.Time) (time.Time, bool) {
	hh, mm, ok := clockOf(s.Time)
	if !ok {
		return time.Time{}, false
	}
	loc := s.location()
	l := now.In(loc)
	at := time.Date(l.Year(), l.Month(), l.Day(), hh, mm, 0, 0, loc)
	// The same wall clock one offset change earlier, when the zone's
	// offset was larger before.
	_, after := at.Zone()
	_, before := at.Add(-3 * time.Hour).Zone()
	if before > after {
		earlier := at.Add(-time.Duration(before-after) * time.Second)
		if e := earlier.In(loc); e.Hour() == hh && e.Minute() == mm && e.Day() == at.Day() {
			at = earlier
		}
	}
	return at, true
}

// Due reports whether the brief is due at now, the last sent at lastSent
// (zero for never): at or after the instant of now's local day, not sent
// since it, and not sent earlier that local day, as after a change of the
// time or the zone. A brief with no time is never due.
func Due(s Settings, lastSent, now time.Time) bool {
	at, ok := Instant(s, now)
	if !ok || now.Before(at) || !lastSent.Before(at) {
		return false
	}
	loc := s.location()
	return lastSent.In(loc).Format(time.DateOnly) != now.In(loc).Format(time.DateOnly)
}
