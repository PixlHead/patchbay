package definition

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // so that a machine without zone files does not refuse every zone
)

// cronField is what one of the five fields of a cron line may hold.
type cronField struct {
	name     string
	min, max int
	names    []string // words for the values from min on
}

var cronFields = [5]cronField{
	{"minute", 0, 59, nil},
	{"hour", 0, 23, nil},
	{"day of the month", 1, 31, nil},
	{"month", 1, 12, strings.Fields("jan feb mar apr may jun jul aug sep oct nov dec")},
	{"day of the week", 0, 7, strings.Fields("sun mon tue wed thu fri sat")}, // 0 and 7 are Sunday
}

// longest is the most days each month can have.
var longest = [12]int{31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

func (c *checker) checkSchedule(path string, t Trigger) {
	for _, err := range checkCron(t.Cron) {
		c.add(path, "cron", RuleSchedule, "%v", err)
	}
	// "Local" is whatever zone the engine's machine is in, not the name of one.
	if _, err := time.LoadLocation(t.Timezone); err != nil || t.Timezone == "Local" {
		c.add(path, "timezone", RuleSchedule, "%q is not a time zone: write an IANA name, such as Europe/Berlin", t.Timezone)
	}
}

// checkCron says why a cron line has no slot, or returns nothing when it has one. It
// reads the line as crontab(5) does: numbers, names, *, lists, ranges and steps.
func checkCron(line string) []error {
	texts := strings.Fields(line)
	if len(texts) != len(cronFields) {
		return []error{fmt.Errorf("%q must have five fields, such as 0 2 * * *", line)}
	}
	var values [len(cronFields)][]int
	var problems []error
	for i, f := range cronFields {
		var err error
		if values[i], err = f.read(texts[i]); err != nil {
			problems = append(problems, err)
		}
	}
	if len(problems) > 0 {
		return problems
	}
	// Every month has every day of the week. When both kinds of day are given, a
	// match of either is enough, so only the day of the month alone can never come.
	if texts[4] != "*" {
		return nil
	}
	first := slices.Min(values[2])
	for _, month := range values[3] {
		if first <= longest[month-1] {
			return nil
		}
	}
	return []error{fmt.Errorf("%q never comes: no month it names has a day %d", line, first)}
}

// read returns the values a field matches. There is at least one.
func (f cronField) read(text string) ([]int, error) {
	var values []int
	for _, part := range strings.Split(text, ",") {
		span, step, stepped := strings.Cut(part, "/")
		from, to, ranged := strings.Cut(span, "-")
		low, high := f.min, f.max
		if span != "*" {
			var err error
			if low, err = f.value(from); err != nil {
				return nil, err
			}
			high = low
			if ranged {
				if high, err = f.value(to); err != nil {
					return nil, err
				}
			}
			if low > high {
				return nil, fmt.Errorf("the %s range %q runs backwards", f.name, span)
			}
		}
		every := uint64(1)
		if stepped {
			if span != "*" && !ranged {
				return nil, fmt.Errorf("the %s step %q needs a range, such as %s-%d/%s", f.name, part, span, f.max, step)
			}
			var err error
			if every, err = strconv.ParseUint(step, 10, 16); err != nil || every == 0 {
				return nil, fmt.Errorf("the %s step %q must end in a whole number above 0", f.name, part)
			}
		}
		for v := low; v <= high; v += int(every) {
			values = append(values, v)
		}
	}
	return values, nil
}

func (f cronField) value(text string) (int, error) {
	if i := slices.Index(f.names, strings.ToLower(text)); i >= 0 {
		return f.min + i, nil
	}
	n, err := strconv.ParseUint(text, 10, 16)
	if err != nil || int(n) < f.min || int(n) > f.max {
		words := ""
		if f.names != nil {
			words = fmt.Sprintf(", or %s to %s", f.names[0], f.names[len(f.names)-1])
		}
		return 0, fmt.Errorf("%q cannot be the %s: use %d to %d%s", text, f.name, f.min, f.max, words)
	}
	return int(n), nil
}
