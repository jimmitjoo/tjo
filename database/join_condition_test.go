package database

import "testing"

// isValidJoinCondition runs on every Join. It compiled its pattern on each
// call, which was about a quarter of a simple join lookup (#295). Matching a
// compiled pattern allocates nothing, so an allocation here means the
// pattern is being compiled again.
func TestJoinConditionCheckDoesNotCompileEachCall(t *testing.T) {
	on := "customers.id = orders.customer_id AND customers.tenant_id = orders.tenant_id"
	if !isValidJoinCondition(on) {
		t.Fatalf("isValidJoinCondition(%q) = false", on)
	}
	if n := testing.AllocsPerRun(100, func() { isValidJoinCondition(on) }); n != 0 {
		t.Errorf("isValidJoinCondition allocates %v times a call, want 0", n)
	}
}

// The pattern itself is unchanged: what it took and refused before, it
// takes and refuses now.
func TestJoinConditionPattern(t *testing.T) {
	for on, want := range map[string]bool{
		"a.id = b.a_id":                   true,
		"a.id=b.a_id":                     true,
		"a.id = b.a_id AND a.t = b.t":     true,
		"a.id = b.a_id OR a.x = b.y":      true,
		"_a.c1 = B_2.c_2":                 true,
		"id = b.a_id":                     false,
		"a.id = 1":                        false,
		"a.id = b.a_id and a.t = b.t":     false,
		"a.id = b.a_id; DROP TABLE users": false,
		"a.id = b.a_id AND":               false,
		"a.id = b.a_id\nAND a.t = b.t":    true,
		"":                                false,
		"a.id = b.a_id -- x":              false,
		"a.id = b.a_id AND (a.t = b.t)":   false,
		"1a.id = b.a_id":                  false,
		"a.id < b.a_id":                   false,
	} {
		if got := isValidJoinCondition(on); got != want {
			t.Errorf("isValidJoinCondition(%q) = %v, want %v", on, got, want)
		}
	}
}

// BenchmarkJoinCondition measures the check every Join runs on its ON
// condition (#295).
func BenchmarkJoinCondition(b *testing.B) {
	on := "customers.id = orders.customer_id AND customers.tenant_id = orders.tenant_id"
	b.ReportAllocs()
	for b.Loop() {
		if !isValidJoinCondition(on) {
			b.Fatal("refused")
		}
	}
}
