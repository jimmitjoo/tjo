package tjo

import "testing"

// IsFloat takes numbers, not NaN or the infinities ParseFloat also reads
// (#546).
func TestIsFloatRefusesNaNAndInfinities(t *testing.T) {
	for _, bad := range []string{"NaN", "nan", "Inf", "-inf", "+Infinity", "1e400", "abc"} {
		v := &Validation{Errors: make(map[string]string)}
		v.IsFloat("price", bad)
		if v.Errors["price"] == "" {
			t.Errorf("IsFloat(%q) passed", bad)
		}
	}
	for _, good := range []string{"1", "-2.5", "1e10", "0"} {
		v := &Validation{Errors: make(map[string]string)}
		v.IsFloat("price", good)
		if v.Errors["price"] != "" {
			t.Errorf("IsFloat(%q) failed", good)
		}
	}
}
