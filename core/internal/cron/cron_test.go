package cron

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func instant(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// slotsAfter returns the next n slots, each found from the one before it.
func slotsAfter(t *testing.T, line, zone string, after time.Time, n int) []string {
	t.Helper()
	var slots []string
	for range n {
		next, err := Next(line, zone, after)
		if err != nil {
			t.Fatal(err)
		}
		if !next.After(after) || next.Location() != time.UTC {
			t.Fatalf("%s: %v does not come after %v, or is not in UTC", line, next, after)
		}
		slots = append(slots, next.Format("2006-01-02 15:04"))
		after = next
	}
	return slots
}

// The slot table of docs/design/m1-saving.md, and more of the same kind.
func TestNextSlots(t *testing.T) {
	const berlin, newYork = "Europe/Berlin", "America/New_York"
	for _, tc := range []struct{ name, line, zone, after, want string }{
		// 28 March 2027: 02:00 to 03:00 is skipped.
		{"skipped, on the hour", "0 2 * * *", berlin, "2027-03-26 12:00", "2027-03-27 01:00, 2027-03-28 01:00, 2027-03-29 00:00"},
		{"skipped, half past", "30 2 * * *", berlin, "2027-03-27 12:00", "2027-03-28 01:00, 2027-03-29 00:30"},
		{"skipped, two on one moment", "0,30 2 * * *", berlin, "2027-03-27 12:00", "2027-03-28 01:00, 2027-03-29 00:00, 2027-03-29 00:30"},
		{"skipped, meets a real one", "0 2,3 * * *", berlin, "2027-03-27 12:00", "2027-03-28 01:00, 2027-03-29 00:00, 2027-03-29 01:00"},
		{"skipped, every hour", "0 * * * *", berlin, "2027-03-27 23:00", "2027-03-28 00:00, 2027-03-28 01:00, 2027-03-28 02:00"},
		{"skipped, every hour at half past", "30 * * * *", berlin, "2027-03-28 00:00", "2027-03-28 00:30, 2027-03-28 01:30"},
		{"skipped, every second hour", "0 */2 * * *", berlin, "2027-03-27 22:30", "2027-03-27 23:00, 2027-03-28 02:00, 2027-03-28 04:00"},
		// 31 October 2027: 02:00 to 03:00 comes twice.
		{"twice, half past", "30 2 * * *", berlin, "2027-10-30 12:00", "2027-10-31 00:30, 2027-11-01 01:30"},
		{"twice, from between the two", "30 2 * * *", berlin, "2027-10-31 01:00", "2027-11-01 01:30"},
		{"twice, every hour", "0 * * * *", berlin, "2027-10-30 23:00", "2027-10-31 00:00, 2027-10-31 01:00, 2027-10-31 02:00"},
		{"twice, every quarter", "*/15 2 * * *", berlin, "2027-10-31 00:00", "2027-10-31 00:15, 2027-10-31 00:30, 2027-10-31 00:45, 2027-11-01 01:00"},

		// 14 March 2027 and 7 November 2027.
		{"New York, skipped", "30 2 * * *", newYork, "2027-03-13 12:00", "2027-03-14 07:00, 2027-03-15 06:30"},
		{"New York, skipped, every hour", "30 * * * *", newYork, "2027-03-14 06:00", "2027-03-14 06:30, 2027-03-14 07:30"},
		{"New York, twice", "30 1 * * *", newYork, "2027-11-06 12:00", "2027-11-07 05:30, 2027-11-08 06:30"},
		{"New York, twice, every hour", "30 * * * *", newYork, "2027-11-07 05:00", "2027-11-07 05:30, 2027-11-07 06:30, 2027-11-07 07:30"},

		// Half an hour is skipped on 3 October 2027.
		{"Lord Howe, skipped", "15 2 * * *", "Australia/Lord_Howe", "2027-10-02 00:00", "2027-10-02 15:30, 2027-10-03 15:15"},
		// Clocks went back from 00:01 to 23:01 the day before, on 2 November 2008.
		{"St John's, the hour before midnight again", "30 * * * *", "America/St_Johns", "2008-11-02 01:45", "2008-11-02 02:00, 2008-11-02 03:00, 2008-11-02 04:00"},
		{"St John's, over midnight", "0,30 */23 * * *", "America/St_Johns", "2008-11-02 01:45", "2008-11-02 02:00, 2008-11-02 02:30, 2008-11-02 03:00, 2008-11-02 03:30, 2008-11-02 04:00"},
		// 30 December 2011 did not take place in Samoa.
		{"Samoa, a skipped day", "0 2 * * *", "Pacific/Apia", "2011-12-29 13:00", "2011-12-30 10:00, 2011-12-30 12:00, 2011-12-31 12:00"},

		{"strictly after", "0 2 * * *", "UTC", "2027-01-01 02:00", "2027-01-02 02:00"},
		{"over a year", "0 0 1 1 *", "UTC", "2027-06-01 00:00", "2028-01-01 00:00, 2029-01-01 00:00"},
		{"a leap day", "0 0 29 2 *", "UTC", "2027-01-01 00:00", "2028-02-29 00:00, 2032-02-29 00:00"},
		{"a leap day, across 2100", "0 0 29 2 *", "UTC", "2096-03-01 00:00", "2104-02-29 00:00"},
		{"a leap day on a Sunday, the longest wait", "0 0 29 2 */7", "UTC", "2088-02-29 00:00", "2128-02-29 00:00"},
		{"the 31st", "0 0 31 * *", "UTC", "2027-01-31 00:00", "2027-03-31 00:00, 2027-05-31 00:00"},

		// January 2027 starts on a Friday.
		{"two limited days, either", "0 9 1 * 1", "UTC", "2027-01-01 00:00", "2027-01-01 09:00, 2027-01-04 09:00, 2027-01-11 09:00"},
		{"every day of the month, both", "0 9 * * 1", "UTC", "2027-01-01 00:00", "2027-01-04 09:00, 2027-01-11 09:00"},
		{"every day of the week, both", "0 9 1 * *", "UTC", "2027-01-01 10:00", "2027-02-01 09:00, 2027-03-01 09:00"},
		{"a step from * in the month, both", "0 9 */10 * 1", "UTC", "2027-01-01 00:00", "2027-01-11 09:00, 2027-02-01 09:00"},
		{"a step from * in the week, both", "0 9 1 * */2", "UTC", "2027-01-01 10:00", "2027-04-01 09:00, 2027-05-01 09:00"},
		{"the same days as a range, either", "0 9 1 * 0-6/2", "UTC", "2027-01-01 00:00", "2027-01-01 09:00, 2027-01-02 09:00, 2027-01-03 09:00"},
		{"Sunday as 0", "0 9 * * 0", "UTC", "2027-01-01 00:00", "2027-01-03 09:00, 2027-01-10 09:00"},
		{"Sunday as 7", "0 9 * * 7", "UTC", "2027-01-01 00:00", "2027-01-03 09:00, 2027-01-10 09:00"},
		{"names", "0 9 * feb Mon-tue", "UTC", "2027-01-01 00:00", "2027-02-01 09:00, 2027-02-02 09:00, 2027-02-08 09:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(slotsAfter(t, tc.line, tc.zone, instant(t, tc.after), strings.Count(tc.want, ",")+1), ", ")
			if got != tc.want {
				t.Errorf("%s in %s after %s\ngot  %s\nwant %s", tc.line, tc.zone, tc.after, got, tc.want)
			}
		})
	}
}

// Seconds and smaller parts of the instant do not matter.
func TestNextWithinAMinute(t *testing.T) {
	at := instant(t, "2027-01-01 02:00")
	for _, back := range []time.Duration{time.Nanosecond, 30 * time.Second} {
		if got, err := Next("* * * * *", "UTC", at.Add(-back)); err != nil || !got.Equal(at) {
			t.Errorf("%v before: got %v, %v", back, got, err)
		}
	}
}

// An hourly line runs in every real hour. Checked against the plain way to do it: look
// at the clock in every minute of a year.
func TestStarHoursMatchTheClock(t *testing.T) {
	for _, zone := range []string{"Europe/Berlin", "America/New_York", "Australia/Lord_Howe", "America/St_Johns", "Asia/Kathmandu"} {
		for _, line := range []string{"7,30 * * * *", "0 */3 * * 1-5"} {
			t.Run(zone+" "+line, func(t *testing.T) {
				t.Parallel()
				loc, err := time.LoadLocation(zone)
				if err != nil {
					t.Fatal(err)
				}
				s, _ := Parse(line)
				at := instant(t, "2027-01-01 00:00")
				var want []string
				for m := at.Add(time.Minute); m.Year() == 2027; m = m.Add(time.Minute) {
					on := m.In(loc)
					if slices.Contains(s.values[minute], on.Minute()) && slices.Contains(s.values[hour], on.Hour()) &&
						slices.Contains(s.values[dayOfWeek], int(on.Weekday())) {
						want = append(want, m.Format("2006-01-02 15:04"))
					}
				}
				if got := slotsAfter(t, line, zone, at, len(want)); !slices.Equal(got, want) {
					t.Errorf("%d slots differ from the clock's", len(want))
				}
			})
		}
	}
}

// A nightly line runs exactly once for every night, whatever the clocks do.
func TestSetHoursRunOnceADay(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"Europe/Berlin", "America/New_York", "Australia/Lord_Howe", "America/Havana"} {
		for h := range 4 {
			loc, err := time.LoadLocation(zone)
			if err != nil {
				t.Fatal(err)
			}
			after := time.Date(2026, 12, 31, 12, 0, 0, 0, loc)
			for day := range 365 {
				next, err := Next(fmt.Sprintf("30 %d * * *", h), zone, after)
				if err != nil {
					t.Fatal(err)
				}
				want := time.Date(2027, 1, 1+day, 12, 0, 0, 0, loc)
				if next.In(loc).YearDay() != want.YearDay() {
					t.Fatalf("%s, %d:30: got %v for %v", zone, h, next.In(loc), want)
				}
				after = next
			}
		}
	}
}

func TestNextRefuses(t *testing.T) {
	for _, tc := range [][2]string{{"0 0 30 2 *", "UTC"}, {"0 0 30 2 */2", "UTC"}, {"nonsense", "UTC"}, {"0 2 * * *", "Europe/Berlim"}} {
		if got, err := Next(tc[0], tc[1], time.Now()); err == nil {
			t.Errorf("%v: got %v", tc, got)
		}
	}
}
