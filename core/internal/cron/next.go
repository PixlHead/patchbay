package cron

import (
	"errors"
	"fmt"
	"slices"
	"time"
	_ "time/tzdata" // so that every zone loads on a machine without zone files
)

// searchYears is how far ahead Next looks. The longest real wait is 40 years: for a
// 29 February on a Sunday, across the year 2100.
const searchYears = 50

// around is more than any zone is ahead of or behind UTC.
const around = 26 * time.Hour

// Next returns the first slot of a line strictly after an instant, in UTC.
func Next(line, timezone string, after time.Time) (time.Time, error) {
	s, zone, err := read(line, timezone)
	if err != nil {
		return time.Time{}, err
	}
	next, found := s.next(zone, after)
	if !found {
		return time.Time{}, fmt.Errorf("%q has no slot in the %d years after %s", line, searchYears, after.UTC().Format(time.RFC3339))
	}
	return next, nil
}

func read(line, timezone string) (*Schedule, *time.Location, error) {
	s, problems := Parse(line)
	if len(problems) > 0 {
		return nil, nil, errors.Join(problems...)
	}
	zone, err := time.LoadLocation(timezone)
	return s, zone, err
}

func (s *Schedule) next(zone *time.Location, after time.Time) (time.Time, bool) {
	// The day before too: when clocks go back over midnight, its last hour is still to come.
	day := dayOf(after, zone).AddDate(0, 0, -1)
	for end := day.AddDate(searchYears, 0, 0); day.Before(end); day = day.AddDate(0, 0, 1) {
		if next, found := s.firstOf(day, zone, after); found {
			// For the same reason the day after can start before this one is over.
			if other, found := s.firstOf(day.AddDate(0, 0, 1), zone, after); found && other.Before(next) {
				next = other
			}
			return next, true
		}
	}
	return time.Time{}, false
}

// firstOf returns the earliest slot of one day that comes after an instant.
func (s *Schedule) firstOf(day time.Time, zone *time.Location, after time.Time) (first time.Time, found bool) {
	slots := s.slotsOf(day, zone)
	if i := slices.IndexFunc(slots, func(slot time.Time) bool { return slot.After(after) }); i >= 0 {
		return slots[i], true
	}
	return first, false
}

// slotsOf returns every slot of one day, the oldest first. The day is written as if it were
// in UTC.
func (s *Schedule) slotsOf(day time.Time, zone *time.Location) []time.Time {
	if !s.matches(day) {
		return nil
	}
	var slots []time.Time
	periods := periodsOf(day, zone)
	for _, h := range s.values[hour] {
		for _, m := range s.values[minute] {
			wall := day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
			slots = append(slots, s.slots(wall, periods)...)
		}
	}
	return inOrder(slots)
}

// inOrder sorts slots, and leaves one of those that are the same instant.
func inOrder(slots []time.Time) []time.Time {
	slices.SortFunc(slots, time.Time.Compare)
	return slices.CompactFunc(slots, time.Time.Equal)
}

func (s *Schedule) matches(day time.Time) bool {
	has := func(field, value int) bool { return slices.Contains(s.values[field], value) }
	if !has(month, int(day.Month())) {
		return false
	}
	inMonth, inWeek := has(dayOfMonth, day.Day()), has(dayOfWeek, int(day.Weekday()))
	if s.eitherDay() {
		return inMonth || inWeek
	}
	return inMonth && inWeek
}

// period is a time during which a zone keeps one distance from UTC. A zero start or
// end means that there is none.
type period struct {
	start, end time.Time
	offset     time.Duration
}

// periodsOf returns the periods that can hold a time of the day, oldest first.
func periodsOf(day time.Time, zone *time.Location) []period {
	var periods []period
	last := day.Add(24*time.Hour + around)
	for at := day.Add(-around); ; {
		start, end := at.In(zone).ZoneBounds()
		_, seconds := at.In(zone).Zone()
		periods = append(periods, period{start, end, time.Duration(seconds) * time.Second})
		if end.IsZero() || end.After(last) {
			return periods
		}
		at = end
	}
}

// slots turns a time on the clock into instants. A time that the clocks skip or show
// twice gives an hour field that starts with * none or both, so that an hourly job
// runs every real hour. Any other gives exactly one: the moment of the change, or the
// first of the two. So a nightly job runs once every night.
func (s *Schedule) slots(wall time.Time, periods []period) []time.Time {
	var slots []time.Time
	for _, p := range periods {
		at := wall.Add(-p.offset)
		if (p.start.IsZero() || !at.Before(p.start)) && (p.end.IsZero() || at.Before(p.end)) {
			slots = append(slots, at)
		}
	}
	if s.star[hour] {
		return slots
	}
	if len(slots) > 0 {
		return slots[:1]
	}
	for i, p := range periods[1:] {
		if !wall.Add(-periods[i].offset).Before(p.start) && wall.Add(-p.offset).Before(p.start) {
			return []time.Time{p.start.UTC()}
		}
	}
	return nil
}
