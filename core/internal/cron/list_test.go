package cron

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// Both lists agree with Next, called again and again, also where the clocks change over
// midnight and where a whole day is left out.
func TestListsAgreeWithNext(t *testing.T) {
	for _, tc := range []struct{ zone, from string }{
		{"Europe/Berlin", "2027-03-27 00:00"}, {"Europe/Berlin", "2027-10-30 00:00"}, {"America/New_York", "2027-11-06 00:00"},
		{"Australia/Lord_Howe", "2027-10-02 00:00"}, {"America/St_Johns", "2008-11-01 00:00"}, {"America/Havana", "2027-03-13 00:00"},
		{"America/Havana", "2027-11-06 00:00"}, {"Pacific/Apia", "2011-12-29 00:00"}, {"UTC", "2027-12-30 00:00"},
	} {
		for _, line := range []string{"*/20 * * * *", "0,30 */23 * * *", "0 0,2 * * *", "30 2 * * *", "0 0 * * *", "30 0-3,23 */2 * *", "15 1 * * 0"} {
			t.Run(tc.zone+" "+line, func(t *testing.T) {
				t.Parallel()
				from := instant(t, tc.from)
				end := from.AddDate(0, 0, 4)
				var all []time.Time
				for at := from; ; {
					next, err := Next(line, tc.zone, at)
					if err != nil {
						t.Fatal(err)
					}
					if next.After(end) {
						break
					}
					all, at = append(all, next), next
				}
				zone, err := time.LoadLocation(tc.zone)
				if err != nil {
					t.Fatal(err)
				}
				_, change := from.In(zone).ZoneBounds()
				random := rand.New(rand.NewPCG(1, 2))
				// Half of the moments are close to the change of the clocks, where it is difficult.
				moment := func() time.Time {
					if random.IntN(2) == 0 && !change.IsZero() && change.Before(end) {
						return change.Add(time.Duration(random.IntN(240)-120) * 30 * time.Second)
					}
					return from.Add(time.Duration(random.IntN(96*60)) * time.Minute)
				}
				for range 400 {
					after, until := moment(), moment()
					if until.Before(after) {
						after, until = until, after
					}
					want := slices.DeleteFunc(slices.Clone(all), func(s time.Time) bool { return !s.After(after) || s.After(until) })
					most := 1 + random.IntN(len(want)+2)
					first, err := First(line, tc.zone, after, until, most)
					if n := min(most, len(want)); err != nil || !slices.EqualFunc(first, want[:n], time.Time.Equal) {
						t.Fatalf("the first %d from %v to %v: got %v, %v, want %v", most, after, until, first, err, want[:n])
					}
					last, err := Last(line, tc.zone, after, until, most)
					if n := max(len(want)-most, 0); err != nil || !slices.EqualFunc(last, want[n:], time.Time.Equal) {
						t.Fatalf("the last %d from %v to %v: got %v, %v, want %v", most, after, until, last, err, want[n:])
					}
				}
			})
		}
	}
}

// The clock lists the slots of a long outage again for each transaction, so this must be quick.
func TestListsOfAYear(t *testing.T) {
	from := instant(t, "2026-06-01 00:00")
	until := from.AddDate(1, 0, 0)
	began := time.Now()
	all, err := First("* * * * *", "Europe/Berlin", from, until, 1<<30)
	if err != nil || len(all) != 365*24*60 {
		t.Fatalf("%d slots, %v", len(all), err)
	}
	t.Logf("the whole year: %v", time.Since(began))
	began = time.Now()
	last, err := Last("* * * * *", "Europe/Berlin", from, until, 10)
	if err != nil || !slices.Equal(last, all[len(all)-10:]) {
		t.Errorf("the last ones: %v, %v", last, err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the last ten took %v", took)
	}
	t.Logf("the last ten: %v", time.Since(began))
}

func TestListsRefuse(t *testing.T) {
	for _, tc := range [][2]string{{"nonsense", "UTC"}, {"0 2 * * *", "Europe/Berlim"}} {
		if got, err := First(tc[0], tc[1], time.Now(), time.Now(), 1); err == nil {
			t.Errorf("%v: got %v", tc, got)
		}
	}
}
