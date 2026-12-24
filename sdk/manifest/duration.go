package manifest

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

// Duration is a whole number and one unit, ms, s, m, h or d, such as "30s" or "3d".
// Manifests and workflow definitions write durations in this form.
type Duration time.Duration

var units = map[string]time.Duration{
	"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour,
}

// UnmarshalText reads the written form.
func (d *Duration) UnmarshalText(b []byte) error {
	s := string(b)
	digits := 0
	for digits < len(s) && '0' <= s[digits] && s[digits] <= '9' {
		digits++
	}
	unit, known := units[s[digits:]]
	if digits == 0 || s[0] == '0' || !known {
		return fmt.Errorf("%q is not a duration such as 30s, 5m or 3d", s)
	}
	n, err := strconv.ParseInt(s[:digits], 10, 64)
	if err != nil || n > math.MaxInt64/int64(unit) {
		return fmt.Errorf("%q is too long; the limit is about 292 years", s)
	}
	*d = Duration(n * int64(unit))
	return nil
}
