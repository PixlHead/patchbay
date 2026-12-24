package manifest

import (
	"testing"
	"time"
)

func TestDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"250ms": 250 * time.Millisecond, "30s": 30 * time.Second, "5m": 5 * time.Minute,
		"12h": 12 * time.Hour, "3d": 72 * time.Hour, "106751d": 106751 * 24 * time.Hour,
	} {
		var d Duration
		if err := d.UnmarshalText([]byte(in)); err != nil || time.Duration(d) != want {
			t.Errorf("%s: got %v, %v", in, time.Duration(d), err)
		}
	}
	for _, in := range []string{"", "5", "m", "0s", "05m", "-1s", "1.5h", "1h30m", "5 m", "1w", "106752d", "99999999999999999999s"} {
		var d Duration
		if err := d.UnmarshalText([]byte(in)); err == nil {
			t.Errorf("%q: got %v, want an error", in, time.Duration(d))
		}
	}
}
