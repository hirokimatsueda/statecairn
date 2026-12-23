package id

import (
	"regexp"
	"testing"
)

func TestNew(t *testing.T) {
	re := regexp.MustCompile(`^team-[0-9A-Za-z]{16}$`)
	seen := map[string]bool{}
	for range 1000 {
		got := New("team")
		if !re.MatchString(got) {
			t.Fatalf("New = %q", got)
		}
		if seen[got] {
			t.Fatalf("duplicate ID %q", got)
		}
		seen[got] = true
	}
}
