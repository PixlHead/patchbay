package definition

import (
	_ "embed"
	"slices"
	"strings"

	"github.com/PixlHead/patchbay/core/internal/cron"
)

// zoneList holds the name of every zone in Go's own copy of the IANA database, sorted.
// time.LoadLocation alone will not do as the check: it asks the machine's files
// first, so its answer differs between machines, and macOS ignores case.
//
//go:embed zones.txt
var zoneList string
var zones = strings.Fields(zoneList)

func (c *checker) checkSchedule(path string, t Trigger) {
	_, problems := cron.Parse(t.Cron)
	for _, err := range problems {
		c.add(path, "cron", RuleSchedule, "%v", err)
	}
	if _, found := slices.BinarySearch(zones, t.Timezone); !found {
		c.add(path, "timezone", RuleSchedule, "%q is not a time zone: write an IANA name with its exact spelling, such as Europe/Berlin", t.Timezone)
	}
}
