package flags

import "testing"

// The bucket a subject lands in is part of every stored rollout: a change to
// how it is computed would move users in and out of a flag on upgrade. These
// values were computed outside Go, with FNV-1a 64 over name + "\x00" + key,
// modulo 100.
func TestTheBucketIsPinned(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		want      int
	}{
		{"new-checkout", "user-1", 73},
		{"new-checkout", "user-2", 40},
		{"new-checkout", "42", 50},
		{"search-v2", "user-1", 65},
		{"search-v2", "tenant-acme", 53},
	} {
		if got := bucket(tc.name, tc.key); got != tc.want {
			t.Errorf("bucket(%q, %q) = %d, want %d", tc.name, tc.key, got, tc.want)
		}
	}
}

// A percentage outside 0 to 100, which SetRule refuses but a row edited by
// hand on a database without the CHECK could hold, is read as the nearest
// end.
func TestAPercentageOutOfRangeIsTheNearestEnd(t *testing.T) {
	for _, tc := range []struct {
		percent int
		want    bool
	}{{150, true}, {-5, false}} {
		if got := (Rule{Percent: tc.percent}).on("new-checkout", Subject{User: "user-1"}); got != tc.want {
			t.Errorf("percent %d: on = %v, want %v", tc.percent, got, tc.want)
		}
	}
}
