package database

import (
	"database/sql"
	"slices"
	"testing"
)

// recordingSeeder appends its name to ran when it runs.
type recordingSeeder struct {
	name string
	ran  *[]string
}

func (s recordingSeeder) Run(*sql.DB) error {
	*s.ran = append(*s.ran, s.name)
	return nil
}

// RunAll runs the seeders in the order they were registered, every time: a
// seeder that inserts rows with a foreign key to another's must run after
// it, and a map's order changes between runs (#372). ListSeeders says the
// same order.
func TestRunAllKeepsTheRegistrationOrder(t *testing.T) {
	want := []string{"users", "teams", "memberships", "invoices", "payments"}
	for run := range 10 {
		var ran []string
		registry := NewSeederRegistry()
		for _, name := range want {
			registry.Register(name, recordingSeeder{name: name, ran: &ran})
		}
		if err := registry.RunAll(nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ran, want) {
			t.Fatalf("run %d: RunAll ran %v, want %v", run, ran, want)
		}
		if got := registry.ListSeeders(); !slices.Equal(got, want) {
			t.Fatalf("run %d: ListSeeders = %v, want %v", run, got, want)
		}
	}
}

// Registering a name again replaces its seeder where it stands: it runs
// once, in its first place, as the new seeder.
func TestRegisteringANameAgainReplacesItInPlace(t *testing.T) {
	var ran []string
	registry := NewSeederRegistry()
	registry.Register("users", recordingSeeder{name: "old users", ran: &ran})
	registry.Register("teams", recordingSeeder{name: "teams", ran: &ran})
	registry.Register("users", recordingSeeder{name: "new users", ran: &ran})

	if err := registry.RunAll(nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"new users", "teams"}; !slices.Equal(ran, want) {
		t.Errorf("RunAll ran %v, want %v", ran, want)
	}
	if got, want := registry.ListSeeders(), []string{"users", "teams"}; !slices.Equal(got, want) {
		t.Errorf("ListSeeders = %v, want %v", got, want)
	}
	ran = nil
	if err := registry.Run(nil, "users"); err != nil || !slices.Equal(ran, []string{"new users"}) {
		t.Errorf("Run(users) ran %v, %v; want the new seeder", ran, err)
	}
}
