// Package cron reads cron lines and finds the slots they give. It is the only reader
// of cron lines, so that the check of a definition, a save and the clock always agree.
package cron

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// field is what one of the five fields of a line may hold.
type field struct {
	name     string
	min, max int
	names    []string // words for the values from min on
}

const (
	minute = iota
	hour
	dayOfMonth
	month
	dayOfWeek
)

var fields = [5]field{
	{"minute", 0, 59, nil},
	{"hour", 0, 23, nil},
	{"day of the month", 1, 31, nil},
	{"month", 1, 12, strings.Fields("jan feb mar apr may jun jul aug sep oct nov dec")},
	{"day of the week", 0, 7, strings.Fields("sun mon tue wed thu fri sat")}, // 0 and 7 are Sunday
}

// longest is the most days each month can have.
var longest = [12]int{31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

// Schedule is a cron line that has been read. It always has a next slot.
type Schedule struct {
	values [5][]int // what each field matches, sorted; Sunday is 0
	star   [5]bool  // whether the field starts with *
}

// Parse reads a line as crontab(5) does: numbers, names, *, lists, ranges and steps.
// It returns everything that is wrong with it, or that it never comes.
func Parse(line string) (*Schedule, []error) {
	texts := strings.Fields(line)
	if len(texts) != len(fields) {
		return nil, []error{fmt.Errorf("%q must have five fields, such as 0 2 * * *", line)}
	}
	s := new(Schedule)
	var problems []error
	for i, f := range fields {
		values, err := f.read(texts[i])
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if i == dayOfWeek {
			for j := range values {
				values[j] %= 7
			}
		}
		slices.Sort(values)
		s.values[i] = slices.Compact(values)
		s.star[i] = strings.HasPrefix(texts[i], "*")
	}
	if len(problems) > 0 {
		return nil, problems
	}
	// Each date falls on every day of the week in some year, and every month has
	// every day of the week. So a line can only fail to come when it needs a day of
	// the month that none of its months has.
	if s.eitherDay() {
		return s, nil
	}
	first := s.values[dayOfMonth][0]
	for _, m := range s.values[month] {
		if first <= longest[m-1] {
			return s, nil
		}
	}
	return nil, []error{fmt.Errorf("%q never comes: no month it names has a day %d", line, first)}
}

// eitherDay says whether a match of one day field is enough. When one of them starts
// with *, both must match.
func (s *Schedule) eitherDay() bool { return !s.star[dayOfMonth] && !s.star[dayOfWeek] }

// read returns the values a field matches. There is at least one.
func (f field) read(text string) ([]int, error) {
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

func (f field) value(text string) (int, error) {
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
