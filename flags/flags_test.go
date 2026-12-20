package flags_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/flags"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

var dialects = map[testdb.Kind]jobs.Dialect{
	testdb.KindPostgres: jobs.DialectPostgres,
	testdb.KindMySQL:    jobs.DialectMySQL,
	testdb.KindSQLite:   jobs.DialectSQLite,
}

var (
	checkout = flags.Flag{Name: "new-checkout", Description: "The new checkout"}
	search   = flags.Flag{Name: "search-v2", Description: "The new search", Default: true}
)

// eachSet runs fn with a migrated set over a database of its own, on every
// database the tests have.
func eachSet(t *testing.T, fn func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set)) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		db := e.Open(t)
		s := newSet(t, db, dialects[e.Kind])
		if err := s.Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		fn(t, db, dialects[e.Kind], s)
	})
}

func newSet(t *testing.T, db *sql.DB, dialect jobs.Dialect) *flags.Set {
	t.Helper()
	s, err := flags.New(db, dialect, checkout, search)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func setRule(t *testing.T, s *flags.Set, name string, r flags.Rule) {
	t.Helper()
	if err := s.SetRule(context.Background(), name, r); err != nil {
		t.Fatal(err)
	}
}

func user(id string) flags.Subject { return flags.Subject{User: id} }

// A flag with no stored rule is its default, and a name that is not defined
// is never on.
func TestAFlagWithoutARuleIsItsDefault(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		if s.Enabled(ctx, "new-checkout", user("1")) {
			t.Error("new-checkout is on without a rule; its default is off")
		}
		if !s.Enabled(ctx, "search-v2", user("1")) {
			t.Error("search-v2 is off without a rule; its default is on")
		}
		if s.Enabled(ctx, "no-such-flag", user("1")) {
			t.Error("a flag that is not defined is on")
		}
	})
}

// A stored rule replaces the default, and reads back as it was written.
func TestARuleReplacesTheDefault(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		setRule(t, s, "search-v2", flags.Rule{Percent: 0})
		if s.Enabled(ctx, "search-v2", user("1")) {
			t.Error("search-v2 is on with a rule of 0 percent")
		}
		want := flags.Rule{Percent: 25, BucketBy: flags.ByTenant, Users: []string{"u-1", "u-2"}, Tenants: []string{"acme"}}
		setRule(t, s, "new-checkout", want)
		got, found, err := s.Rule(ctx, "new-checkout")
		if err != nil || !found {
			t.Fatalf("Rule = %v, %v", found, err)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("Rule = %+v, want %+v", got, want)
		}
		// Written again, it is replaced, not added.
		setRule(t, s, "new-checkout", flags.Rule{Percent: 100})
		if got, _, _ := s.Rule(ctx, "new-checkout"); got.Percent != 100 || len(got.Users) != 0 {
			t.Errorf("the second SetRule left %+v", got)
		}
	})
}

// Users and tenants in a rule's lists always get the flag, and a disabled
// rule gives it to nobody, lists and all.
func TestListsAndTheKillSwitch(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		rule := flags.Rule{Users: []string{"u-1"}, Tenants: []string{"acme"}}
		setRule(t, s, "new-checkout", rule)
		for who, want := range map[flags.Subject]bool{
			{User: "u-1"}:                 true,
			{User: "u-9", Tenant: "acme"}: true,
			{User: "u-9", Tenant: "beta"}: false,
			{}:                            false,
		} {
			if got := s.Enabled(ctx, "new-checkout", who); got != want {
				t.Errorf("Enabled for %+v = %v, want %v", who, got, want)
			}
		}
		rule.Disabled = true
		rule.Percent = 100
		setRule(t, s, "new-checkout", rule)
		if s.Enabled(ctx, "new-checkout", flags.Subject{User: "u-1", Tenant: "acme"}) {
			t.Error("a disabled rule still gives the flag to a listed user")
		}
	})
}

// A percentage rollout is stable per user: each user gets the same answer
// from every set (every request, every instance), about the share asked for
// gets it, and raising the share only adds users.
func TestAPercentageIsStablePerUserAndOnlyGrows(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		const users = 10_000
		setRule(t, s, "new-checkout", flags.Rule{Percent: 10})
		other := newSet(t, db, dialect) // another instance on the same rules

		at10 := map[string]bool{}
		for i := range users {
			id := fmt.Sprint("user-", i)
			on := s.Enabled(ctx, "new-checkout", user(id))
			if again := other.Enabled(ctx, "new-checkout", user(id)); again != on {
				t.Fatalf("%s: %v from one set and %v from another", id, on, again)
			}
			if on {
				at10[id] = true
			}
		}
		if share := float64(len(at10)) / users; math.Abs(share-0.10) > 0.02 {
			t.Errorf("%d of %d users are in a 10 percent rollout", len(at10), users)
		}

		setRule(t, s, "new-checkout", flags.Rule{Percent: 30})
		at30 := 0
		for i := range users {
			id := fmt.Sprint("user-", i)
			on := s.Enabled(ctx, "new-checkout", user(id))
			if at10[id] && !on {
				t.Fatalf("%s had the flag at 10 percent and lost it at 30", id)
			}
			if on {
				at30++
			}
		}
		if share := float64(at30) / users; math.Abs(share-0.30) > 0.02 {
			t.Errorf("%d of %d users are in a 30 percent rollout", at30, users)
		}
	})
}

// Two flags at the same percentage reach different users: the bucket is
// salted with the flag's name, so the same 10 percent do not get every new
// feature first.
func TestEachFlagHasItsOwnBuckets(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		setRule(t, s, "new-checkout", flags.Rule{Percent: 50})
		setRule(t, s, "search-v2", flags.Rule{Percent: 50})
		same := 0
		for i := range 1000 {
			who := user(fmt.Sprint("user-", i))
			if s.Enabled(ctx, "new-checkout", who) == s.Enabled(ctx, "search-v2", who) {
				same++
			}
		}
		if same > 600 || same < 400 {
			t.Errorf("%d of 1000 users have the same answer for both flags, want about half", same)
		}
	})
}

// A percentage by tenant puts a whole tenant in or out, and a subject with
// no key gets a rollout only at 100 percent.
func TestAPercentageByTenantAndASubjectWithoutAKey(t *testing.T) {
	eachSet(t, func(t *testing.T, _ *sql.DB, _ jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		setRule(t, s, "new-checkout", flags.Rule{Percent: 50, BucketBy: flags.ByTenant})
		for i := range 50 {
			tenant := fmt.Sprint("tenant-", i)
			first := s.Enabled(ctx, "new-checkout", flags.Subject{User: "a", Tenant: tenant})
			for _, u := range []string{"b", "c", "d"} {
				if s.Enabled(ctx, "new-checkout", flags.Subject{User: u, Tenant: tenant}) != first {
					t.Fatalf("users of %s get different answers in a rollout by tenant", tenant)
				}
			}
		}
		if s.Enabled(ctx, "new-checkout", flags.Subject{User: "a"}) {
			t.Error("a subject with no tenant is in a rollout by tenant below 100 percent")
		}
		setRule(t, s, "new-checkout", flags.Rule{Percent: 100})
		if !s.Enabled(ctx, "new-checkout", flags.Subject{}) {
			t.Error("an anonymous subject is not in a 100 percent rollout")
		}
	})
}

// A database that cannot be read gives the defaults: an outage never turns
// a flag on.
func TestAnUnreadableDatabaseGivesTheDefaults(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, _ jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		setRule(t, s, "new-checkout", flags.Rule{Percent: 100})
		setRule(t, s, "search-v2", flags.Rule{Percent: 0})
		db.Close()
		if s.Enabled(ctx, "new-checkout", user("1")) {
			t.Error("new-checkout is on with the database gone; its default is off")
		}
		if !s.Enabled(ctx, "search-v2", user("1")) {
			t.Error("search-v2 is off with the database gone; its default is on")
		}
	})
}

// What New and SetRule refuse: a name that is empty, too long or not of
// a-z, 0-9, - and _, a name defined twice, a rule for a flag that is not
// defined, and a percentage outside 0 to 100.
func TestWhatIsRefused(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, defined := range [][]flags.Flag{
		{{Name: ""}},
		{{Name: "New Checkout"}},
		{{Name: strings.Repeat("a", 101)}},
		{checkout, checkout},
	} {
		if _, err := flags.New(db, jobs.DialectSQLite, defined...); err == nil {
			t.Errorf("New accepted %+v", defined)
		}
	}
	s := newSet(t, db, jobs.DialectSQLite)
	ctx := context.Background()
	for name, r := range map[string]flags.Rule{
		"no-such-flag": {Percent: 10},
		"new-checkout": {Percent: 101},
		"search-v2":    {Percent: -1},
	} {
		if err := s.SetRule(ctx, name, r); err == nil {
			t.Errorf("SetRule(%q, %+v) was accepted", name, r)
		}
	}
	if err := s.SetRule(ctx, "new-checkout", flags.Rule{BucketBy: "planet"}); err == nil {
		t.Error("SetRule accepted an unknown BucketBy")
	}
	if err := s.SetRule(ctx, "new-checkout", flags.Rule{Users: []string{"a\nb"}}); err == nil {
		t.Error("SetRule accepted an ID with a line break, which the stored list cannot hold")
	}
}

// A rule edited outside SetRule (in the admin panel's text areas, or in SQL)
// is read defensively: lists split on CRLF as on LF with blank lines and
// spaces dropped, so an anonymous subject never matches an empty line; a
// percentage above 100 is everyone and below 0 nobody; and an unknown
// BucketBy puts nobody in by percentage.
func TestARuleEditedOutsideSetRuleIsReadDefensively(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		write := func(disabled bool, percent int, by, users, tenants string) {
			t.Helper()
			if _, err := db.Exec(`DELETE FROM tjo_flags`); err != nil {
				t.Fatal(err)
			}
			q := `INSERT INTO tjo_flags (name, disabled, percent, bucket_by, users, tenants, updated_at) VALUES (?, ?, ?, ?, ?, ?, 0)`
			if dialect == jobs.DialectPostgres {
				q = `INSERT INTO tjo_flags (name, disabled, percent, bucket_by, users, tenants, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 0)`
			}
			if _, err := db.Exec(q, "new-checkout", disabled, percent, by, users, tenants); err != nil {
				t.Fatal(err)
			}
		}

		write(false, 0, "user", "\r\n a \r\n\r\nb\r\n", "\n\n")
		if r, _, err := s.Rule(ctx, "new-checkout"); err != nil || fmt.Sprint(r.Users) != "[a b]" || len(r.Tenants) != 0 {
			t.Errorf("Rule = %+v, %v; want users [a b] and no tenants", r, err)
		}
		for who, want := range map[flags.Subject]bool{{User: "a"}: true, {User: "b"}: true, {}: false, {User: " a "}: false} {
			if got := s.Enabled(ctx, "new-checkout", who); got != want {
				t.Errorf("Enabled for %+v = %v, want %v", who, got, want)
			}
		}

		// The CHECK keeps percent in range on these databases, so the
		// unknown BucketBy is the case SQL can still store.
		write(false, 50, "planet", "", "")
		for i := range 200 {
			who := flags.Subject{User: fmt.Sprint("user-", i), Tenant: fmt.Sprint("tenant-", i)}
			if s.Enabled(ctx, "new-checkout", who) {
				t.Fatalf("%+v is in a rollout with an unknown BucketBy", who)
			}
		}
	})
}

func TestNewNeedsADatabase(t *testing.T) {
	if _, err := flags.New(nil, jobs.DialectSQLite, checkout); err == nil {
		t.Error("New accepted a nil database")
	}
}

// disabled is a boolean column, so a rule written with a Go bool (as the
// admin panel writes a checkbox) is stored and read on every database.
func TestAKillSwitchWrittenAsABooleanIsRead(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		if err := s.SetRule(ctx, "new-checkout", flags.Rule{Percent: 100}); err != nil {
			t.Fatal(err)
		}
		q := `UPDATE tjo_flags SET disabled = ? WHERE name = ?`
		if dialect == jobs.DialectPostgres {
			q = `UPDATE tjo_flags SET disabled = $1 WHERE name = $2`
		}
		for _, off := range []bool{true, false} {
			if _, err := db.Exec(q, off, "new-checkout"); err != nil {
				t.Fatalf("writing disabled = %v: %v", off, err)
			}
			if got := s.Enabled(ctx, "new-checkout", flags.Subject{User: "u"}); got == off {
				t.Errorf("disabled = %v: Enabled = %v", off, got)
			}
		}
	})
}
