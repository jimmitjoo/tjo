package flags_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/flags"
	"github.com/jimmitjoo/tjo/jobs"
)

// Sync gives every defined flag a row, so the admin panel lists it: a row
// that answers as the flag's default does, for every subject. A flag that
// has a rule keeps it, and a second Sync changes nothing.
func TestSyncGivesEveryFlagARowAndKeepsRules(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		setRule(t, s, "new-checkout", flags.Rule{Users: []string{"a"}})
		for range 2 {
			if err := s.Sync(ctx); err != nil {
				t.Fatal(err)
			}
		}

		var rows int
		if err := db.QueryRow(`SELECT COUNT(*) FROM tjo_flags`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 2 {
			t.Errorf("%d rows, want one per defined flag", rows)
		}
		if r, _, err := s.Rule(ctx, "new-checkout"); err != nil || fmt.Sprint(r.Users) != "[a]" {
			t.Errorf("Sync replaced a rule: %+v, %v", r, err)
		}
		if _, ok, err := s.Rule(ctx, "search-v2"); !ok || err != nil {
			t.Fatalf("search-v2 has no row after Sync: %v", err)
		}
		for _, who := range []flags.Subject{{User: "u-1"}, {Tenant: "t-1"}, {}} {
			if !s.Enabled(ctx, "search-v2", who) {
				t.Errorf("search-v2's synced row is off for %+v; its default is on", who)
			}
			if s.Enabled(ctx, "new-checkout", who) {
				t.Errorf("new-checkout is on for %+v", who)
			}
		}
	})
}

var adminDrivers = map[jobs.Dialect]string{
	jobs.DialectPostgres: "pgx",
	jobs.DialectMySQL:    "mysql",
	jobs.DialectSQLite:   "sqlite",
}

// A rule edited in the admin panel, through flags.Row, is the rule the set
// answers by on the next question. The key is the flag's name, a string,
// and the lists are text areas: a browser sends CRLF, and an emptied list
// is posted as nothing.
func TestARuleEditedInTheAdminPanel(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		ctx := context.Background()
		if err := s.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		panel := admin.New(admin.Config{DB: db, Driver: adminDrivers[dialect], Authorizer: admin.AllowAll})
		panel.Register(admin.Resource{Model: flags.Row{}, Table: "tjo_flags", Name: "flags", PrimaryKey: "name"})
		h := panel.Handler("/admin")

		page := httptest.NewRecorder()
		h.ServeHTTP(page, httptest.NewRequest("GET", "/r/flags/new-checkout", nil))
		if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "new-checkout") {
			t.Fatalf("edit screen: %d\n%s", page.Code, page.Body.String())
		}

		edit := func(form url.Values) {
			t.Helper()
			r := httptest.NewRequest("POST", "/r/flags/new-checkout", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("edit %v: %d\n%s", form, rec.Code, rec.Body.String())
			}
		}
		on := func(who flags.Subject) bool { return s.Enabled(ctx, "new-checkout", who) }

		edit(url.Values{"percent": {"0"}, "bucket_by": {"user"}, "users": {"a\r\nb\r\n"}, "tenants": {"acme"}})
		if !on(user("a")) || !on(user("b")) || on(user("c")) || !on(flags.Subject{Tenant: "acme"}) {
			t.Error("the lists edited in the panel are not the rule")
		}

		edit(url.Values{"disabled": {"on"}, "percent": {"0"}, "bucket_by": {"user"}, "users": {"a"}, "tenants": {""}})
		if on(user("a")) {
			t.Error("the kill switch set in the panel does not hold")
		}

		// Emptied lists and everyone by percentage; the other flag is unharmed.
		edit(url.Values{"percent": {"100"}, "bucket_by": {"user"}, "users": {""}, "tenants": {""}})
		if r, _, err := s.Rule(ctx, "new-checkout"); err != nil || len(r.Users) != 0 || len(r.Tenants) != 0 {
			t.Errorf("Rule after emptying the lists = %+v, %v", r, err)
		}
		if !on(flags.Subject{}) || !s.Enabled(ctx, "search-v2", user("a")) {
			t.Error("a rule with emptied lists is not read")
		}
	})
}

// TemplateFunc is the flag function for render.RequestFuncs: bound to a
// request, it answers as flags.Enabled does for that request.
func TestTemplateFuncAnswersForTheRequest(t *testing.T) {
	eachSet(t, func(t *testing.T, db *sql.DB, dialect jobs.Dialect, s *flags.Set) {
		setRule(t, s, "new-checkout", flags.Rule{Users: []string{"a"}})
		h := s.Middleware(func(r *http.Request) flags.Subject {
			return flags.Subject{User: r.Header.Get("X-User")}
		})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flag, ok := flags.TemplateFunc(r).(func(string) bool)
			if !ok {
				t.Fatalf("TemplateFunc returned %T", flags.TemplateFunc(r))
			}
			fmt.Fprint(w, flag("new-checkout"), flag("search-v2"))
		}))
		for who, want := range map[string]string{"a": "true true", "b": "false true"} {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("X-User", who)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Body.String() != want {
				t.Errorf("user %s: %s, want %s", who, rec.Body.String(), want)
			}
		}
	})
}
