package text

import "testing"

func TestStorable(t *testing.T) {
	if got, want := Storable("a\x00b\xff\xfec é"), "a\uFFFDb\uFFFDc é"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestCut(t *testing.T) {
	for _, tc := range []struct {
		text string
		most int
		want string
	}{
		{"", 3, ""}, {"abc", 3, "abc"}, {"abcd", 3, "abc [cut]"},
		{"abé", 3, "ab [cut]"}, {"abé", 4, "abé"}, {"日本", 5, "日 [cut]"}, {"日", 1, " [cut]"},
	} {
		if got := Cut(tc.text, tc.most); got != tc.want {
			t.Errorf("Cut(%q, %d) = %q, want %q", tc.text, tc.most, got, tc.want)
		}
	}
}
