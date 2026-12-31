package cron

import (
	"slices"
	"time"
)

// First returns the oldest slots of a line strictly after one instant and not after another, at
// most this many, the oldest first. A day at a time, so that a year of minutes takes a moment.
func First(line, timezone string, after, until time.Time, most int) ([]time.Time, error) {
	return list(line, timezone, after, until, most, false)
}

// Last returns the newest of these slots instead, also the oldest first.
func Last(line, timezone string, after, until time.Time, most int) ([]time.Time, error) {
	return list(line, timezone, after, until, most, true)
}

func list(line, timezone string, after, until time.Time, most int, newest bool) ([]time.Time, error) {
	s, zone, err := read(line, timezone)
	if err != nil {
		return nil, err
	}
	// The days before and after too, for the reasons that next gives.
	from, to := dayOf(after, zone).AddDate(0, 0, -1), dayOf(until, zone).AddDate(0, 0, 1)
	day, step := from, 1
	if newest {
		day, step = to, -1
	}
	var found []time.Time
	for ; !day.Before(from) && !day.After(to); day = day.AddDate(0, 0, step) {
		// Only the slots of two days in a row can overlap, so one more day is enough.
		enough := len(found) >= most
		slots := slices.DeleteFunc(s.slotsOf(day, zone), func(slot time.Time) bool { return !slot.After(after) || slot.After(until) })
		if newest {
			slots, found = found, slots
		}
		overlap := len(found) > 0 && len(slots) > 0 && !slots[0].After(found[len(found)-1])
		if found = append(found, slots...); overlap {
			found = inOrder(found)
		}
		if enough {
			break
		}
	}
	if len(found) > most && newest {
		return found[len(found)-most:], nil
	}
	return found[:min(len(found), most)], nil
}

// dayOf is the date that the clocks of a zone show, written as if it were in UTC.
func dayOf(at time.Time, zone *time.Location) time.Time {
	y, m, d := at.In(zone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
