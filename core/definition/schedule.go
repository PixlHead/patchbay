package definition

import (
	_ "embed"
	"errors"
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

// checkInput checks what a schedule starts its runs with. Its input and the defaults are all there
// is, so nobody could correct it later.
func (c *checker) checkInput(path string, w *Workflow, t Trigger) {
	if c.unsound {
		return
	}
	_, err := w.TriggerInput(t)
	problems, ok := errors.AsType[Problems](err)
	if err != nil && !ok {
		c.add(path, "input", RuleSchema, "%v", err)
	}
	for _, p := range problems {
		p.Path, p.Field = path, strings.TrimSuffix("input."+p.Field, ".")
		c.problems = append(c.problems, p)
	}
}

func (c *checker) checkSchedule(path string, t Trigger) {
	_, problems := cron.Parse(t.Cron)
	for _, err := range problems {
		c.add(path, "cron", RuleSchedule, "%v", err)
	}
	if _, found := slices.BinarySearch(zones, t.Timezone); !found {
		c.add(path, "timezone", RuleSchedule, "%q is not a time zone: write an IANA name with its exact spelling, such as Europe/Berlin", t.Timezone)
	}
}
