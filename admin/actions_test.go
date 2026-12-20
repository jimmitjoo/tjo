package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
)

// runs counts the calls an action's Run got, by record key.
type runs struct {
	mu  sync.Mutex
	ids []string
}

func (r *runs) add(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, id)
}

func (r *runs) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

// unpublished applies to an article that is not published: the seed's
// first one is, the second and third are not.
func unpublished(_ Context, record map[string]any) bool {
	return !parseBool(display(record["published"]))
}

// actionPanel registers articles with a "feature" row action (When:
// unpublished, Bulk) that records its calls and fails as fail says, and a
// "publish" bulk action. The audit table is migrated.
func actionPanel(t *testing.T, db *sql.DB, driver string, authorizer Authorizer, readOnly bool, fail func(id string) error) (*Panel, *runs, *runs) {
	t.Helper()
	featured, published := &runs{}, &runs{}
	panel := New(Config{DB: db, Driver: driver, Authorizer: authorizer, Actor: func(Context) string { return "ops@example.com" }})
	panel.Register(Resource{
		Model: Article{}, Table: "articles", ReadOnly: readOnly,
		RowActions: []RowAction{{
			Name: "feature", Label: "Feature", Bulk: true, When: unpublished,
			Run: func(ctx Context, id string, record map[string]any) error {
				featured.add(id)
				if display(record["id"]) != id {
					return fmt.Errorf("Run got record %v for id %s", record["id"], id)
				}
				if fail != nil {
					return fail(id)
				}
				return nil
			},
		}},
		BulkActions: []BulkAction{{
			Name: "publish", Label: "Publish",
			Run: func(ctx Context, ids []string) error {
				for _, id := range ids {
					published.add(id)
				}
				return nil
			},
		}},
	}, Resource{Model: Author{}, Table: "authors"})
	if err := panel.Err(); err != nil {
		t.Fatal(err)
	}
	if err := panel.Audit().Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return panel, featured, published
}

func runEntries(t *testing.T, p *Panel, id string) []Entry {
	t.Helper()
	entries, err := p.Audit().For(context.Background(), "articles", id, 20)
	if err != nil {
		t.Fatal(err)
	}
	var out []Entry
	for _, e := range entries {
		if strings.HasPrefix(string(e.Action), "run:") {
			out = append(out, e)
		}
	}
	return out
}

// An action, a resource or a record that does not exist is 404, on the row
// route and on the bulk route, and nothing runs.
func TestAnUnknownActionIs404(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, published := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")

		for _, path := range []string{
			"/r/articles/2/run/nope",
			"/r/articles/2/run/publish", // a bulk action is not a row action
			"/r/articles/2/run/delete",
			"/r/articles/2/run/Feature",
			"/r/nosuch/2/run/feature",
			"/r/articles/999/run/feature",
		} {
			if code := post(t, h, path, nil).Code; code != http.StatusNotFound {
				t.Errorf("POST %s = %d, want 404", path, code)
			}
		}
		for _, name := range []string{"nope", "", "Feature"} {
			if code := post(t, h, "/bulk/articles", url.Values{"action": {name}, "ids": {"2"}}).Code; code != http.StatusNotFound {
				t.Errorf("bulk %q = %d, want 404", name, code)
			}
		}
		// A row action without Bulk is not offered for the selected rows.
		single := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		ran := &runs{}
		single.Register(Resource{Model: Article{}, Table: "articles", RowActions: []RowAction{{
			Name: "one", Run: func(_ Context, id string, _ map[string]any) error { ran.add(id); return nil },
		}}})
		if code := post(t, single.Handler("/admin"), "/bulk/articles", url.Values{"action": {"one"}, "ids": {"2"}}).Code; code != http.StatusNotFound {
			t.Errorf("bulk of a row action without Bulk = %d, want 404", code)
		}
		if len(featured.got())+len(published.got())+len(ran.got()) != 0 {
			t.Errorf("an unknown action ran something: %v %v %v", featured.got(), published.got(), ran.got())
		}
	})
}

// RunAction is asked about the record the action is posted for, before Run:
// refused, it is 403 to a known account and 404 to nobody, and Run is not
// called. The authorizer is given the record and its typed model.
func TestAnActionThatIsNotGrantedIsRefusedAndDoesNotRun(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		var asked []Query
		var mu sync.Mutex
		rules := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action != RunAction("feature") {
				return nil
			}
			mu.Lock()
			asked = append(asked, q)
			mu.Unlock()
			// Only article 3, judged by its record: a check without the
			// record, or with another one, refuses.
			if q.Record == nil || display(q.Record["id"]) != "3" {
				return ErrForbidden
			}
			if a, ok := q.Model.(*Article); !ok || a.Title != "Third post" {
				return ErrForbidden
			}
			return nil
		})
		panel, featured, _ := actionPanel(t, db, driver, rules, false, nil)
		h := panel.Handler("/admin")

		if code := post(t, h, "/r/articles/2/run/feature", nil).Code; code != http.StatusForbidden {
			t.Errorf("a refused action = %d, want 403", code)
		}
		if got := featured.got(); len(got) != 0 {
			t.Fatalf("a refused action ran: %v", got)
		}
		if res := post(t, h, "/r/articles/3/run/feature", nil); res.Code != http.StatusSeeOther {
			t.Fatalf("a granted action = %d, want 303\n%s", res.Code, res.Body.String())
		}
		if got := featured.got(); len(got) != 1 || got[0] != "3" {
			t.Errorf("Run calls %v, want [3]", got)
		}
		if len(asked) == 0 || asked[0].Resource != "articles" || asked[0].Field != "" {
			t.Errorf("the authorizer was asked %+v", asked)
		}
		if len(runEntries(t, panel, "2")) != 0 {
			t.Error("a refused action was audited as run")
		}

		anonymous := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == RunAction("feature") {
				return ErrUnauthenticated
			}
			return nil
		})
		panel, featured, _ = actionPanel(t, db, driver, anonymous, false, nil)
		if code := post(t, panel.Handler("/admin"), "/r/articles/3/run/feature", nil).Code; code != http.StatusNotFound {
			t.Errorf("an action for nobody = %d, want 404", code)
		}
		if len(featured.got()) != 0 {
			t.Error("an action ran for nobody")
		}

		// RoleAuthorizer refuses an action its map does not name, and
		// DefaultPermissions names none.
		roles := RoleAuthorizer(nil, nil, func(Context) (string, string, error) { return "org", "account", nil }, DefaultPermissions())
		err := roles.Allow(Context{Context: t.Context(), Request: httptest.NewRequest("GET", "/", nil)}, Query{Action: RunAction("feature"), Resource: "articles"})
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("RoleAuthorizer on an unmapped action: %v, want ErrForbidden", err)
		}
	})
}

// When is asked on the POST, not only when the button is drawn: an action
// that does not apply to the record now is 422 on its screen, Run is not
// called, and nothing is audited. The screen offers it only where it
// applies.
func TestWhenIsAskedOnThePost(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")

		res := post(t, h, "/r/articles/1/run/feature", nil)
		if res.Code != http.StatusUnprocessableEntity {
			t.Fatalf("an action When refuses = %d, want 422", res.Code)
		}
		if body := res.Body.String(); !strings.Contains(body, "Feature does not apply to this record now.") || !strings.Contains(body, "First post") {
			t.Errorf("the 422 is not the record's screen saying why:\n%s", body)
		}
		if got := featured.got(); len(got) != 0 {
			t.Fatalf("Run was called where When said no: %v", got)
		}
		if len(runEntries(t, panel, "1")) != 0 {
			t.Error("an action that did not run was audited")
		}

		button := `action="/admin/r/articles/2/run/feature"`
		if body := get(t, h, "/r/articles/2").Body.String(); !strings.Contains(body, button) {
			t.Error("the record the action applies to does not offer it")
		}
		if body := get(t, h, "/r/articles/1").Body.String(); strings.Contains(body, "/run/feature") {
			t.Error("the record the action does not apply to offers it")
		}
	})
}

// Only a Problem's text is shown. Any other error's text, which can carry a
// query or a provider's answer, is not shown anywhere and is logged.
func TestOnlyAProblemsTextIsShown(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		logged := captureSlog(t)

		fail := func(id string) error {
			switch id {
			case "2":
				return Problem("This article is locked by its editor")
			case "3":
				return errors.New(`pq: duplicate key "LEAKED-DETAIL"`)
			}
			return nil
		}
		panel, _, _ := actionPanel(t, db, driver, AllowAll, false, fail)
		h := panel.Handler("/admin")

		problem := post(t, h, "/r/articles/2/run/feature", nil)
		if problem.Code != http.StatusUnprocessableEntity || !strings.Contains(problem.Body.String(), "This article is locked by its editor") {
			t.Errorf("a Problem = %d, without its text:\n%s", problem.Code, problem.Body.String())
		}
		if strings.Contains(logged.String(), "locked by its editor") {
			t.Error("a Problem was logged as a failure")
		}

		plain := post(t, h, "/r/articles/3/run/feature", nil)
		body := plain.Body.String()
		if plain.Code != http.StatusUnprocessableEntity || strings.Contains(body, "LEAKED-DETAIL") || strings.Contains(body, "duplicate key") {
			t.Errorf("a plain error = %d, showing its text:\n%s", plain.Code, body)
		}
		if !strings.Contains(body, "Feature did not work.") {
			t.Errorf("a plain error does not say the action failed:\n%s", body)
		}
		if !strings.Contains(logged.String(), "LEAKED-DETAIL") || !strings.Contains(logged.String(), "action=feature") {
			t.Errorf("a plain error was not logged with the action: %s", logged.String())
		}

		// A Problem wrapped by the application is still the Problem's text,
		// and only that.
		wrapped := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		wrapped.Register(Resource{Model: Article{}, Table: "articles", RowActions: []RowAction{{
			Name: "wrap", Run: func(Context, string, map[string]any) error {
				return fmt.Errorf("orders.go:12 WRAPPER-DETAIL: %w", Problem("Already refunded"))
			},
		}}})
		res := post(t, wrapped.Handler("/admin"), "/r/articles/2/run/wrap", nil)
		if !strings.Contains(res.Body.String(), "Already refunded") || strings.Contains(res.Body.String(), "WRAPPER-DETAIL") {
			t.Errorf("a wrapped Problem = %d:\n%s", res.Code, res.Body.String())
		}
	})
}

// Someone who may run an action on a record and not view it is told why it
// did not run, and is not shown the record in the answer.
func TestAProblemIsNotARecordScreenForSomeoneWhoMayNotView(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		rules := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionView && q.Record != nil {
				return ErrForbidden
			}
			return nil
		})
		panel, _, _ := actionPanel(t, db, driver, rules, false, func(string) error { return Problem("Locked") })
		for _, path := range []string{"/r/articles/1/run/feature", "/r/articles/2/run/feature"} {
			res := post(t, panel.Handler("/admin"), path, nil)
			if res.Code != http.StatusUnprocessableEntity {
				t.Errorf("POST %s = %d, want 422", path, res.Code)
			}
			if body := res.Body.String(); strings.Contains(body, "post") || strings.Contains(body, "<form") {
				t.Errorf("POST %s showed the record to someone who may not view it:\n%s", path, body)
			}
		}
	})
}

// A successful action goes back to the record with ?ran=<name>, which the
// screen reports with the action's label. A name in ?ran= that is not one of
// the resource's row actions says nothing: the URL is a link anybody can
// send.
func TestRanNamesTheActionAndNothingElse(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, _, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")

		res := post(t, h, "/r/articles/2/run/feature", nil)
		if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/admin/r/articles/2?ran=feature" {
			t.Fatalf("a successful action = %d to %q", res.Code, res.Header().Get("Location"))
		}
		if body := get(t, h, "/r/articles/2?ran=feature").Body.String(); !strings.Contains(body, "Feature: done.") {
			t.Error("the record's screen does not say the action ran")
		}
		for _, ran := range []string{"bogus", "publish", "delete", "%3Cscript%3E", "Feature"} {
			body := get(t, h, "/r/articles/2?ran="+ran).Body.String()
			if strings.Contains(body, ": done.") || strings.Contains(body, `role="status"`) {
				t.Errorf("?ran=%s reports something", ran)
			}
		}

		// The form opened from a return parameter keeps it through the action.
		res = post(t, h, "/r/articles/2/run/feature?return=authors%2F1", nil)
		if loc := res.Header().Get("Location"); loc != "/admin/r/articles/2?ran=feature&return=authors%2F1" {
			t.Errorf("an action with a return parameter goes to %q", loc)
		}
		if body := get(t, h, "/r/articles/2?return=authors%2F1").Body.String(); !strings.Contains(body, `action="/admin/r/articles/2/run/feature?return=authors%2F1"`) {
			t.Error("the action form does not carry the return parameter")
		}
	})
}

// No redirect after an action carries an error's text, a Problem's
// included: the bulk route's carries the name and three integers, nothing
// else.
func TestNoErrorTextReachesARedirect(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		fail := func(id string) error {
			if id == "2" {
				return Problem("PROBLEM-TEXT")
			}
			return errors.New("ERROR-TEXT")
		}
		panel, _, _ := actionPanel(t, db, driver, AllowAll, false, fail)
		failing := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		failing.Register(Resource{Model: Article{}, Table: "articles", BulkActions: []BulkAction{{
			Name: "publish", Run: func(Context, []string) error { return errors.New("BULK-ERROR-TEXT") },
		}}})

		for _, c := range []struct {
			h    http.Handler
			path string
			form url.Values
		}{
			{panel.Handler("/admin"), "/r/articles/2/run/feature", nil},
			{panel.Handler("/admin"), "/r/articles/3/run/feature", nil},
			{panel.Handler("/admin"), "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"1", "2", "3"}}},
			{failing.Handler("/admin"), "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1", "2"}}},
		} {
			res := post(t, c.h, c.path, c.form)
			loc := res.Header().Get("Location")
			if strings.Contains(loc, "TEXT") || strings.Contains(loc, "PROBLEM") {
				t.Errorf("POST %s redirects with an error: %s", c.path, loc)
			}
			if c.form == nil {
				continue
			}
			u, err := url.Parse(loc)
			if err != nil || res.Code != http.StatusSeeOther {
				t.Fatalf("bulk = %d %q", res.Code, loc)
			}
			for key, values := range u.Query() {
				switch key {
				case "ran":
				case "ok", "failed", "skipped":
					for _, v := range values {
						if strings.Trim(v, "0123456789") != "" {
							t.Errorf("bulk %s=%q is not an integer", key, v)
						}
					}
				default:
					t.Errorf("bulk redirect carries %s=%v", key, values)
				}
			}
		}
	})
}

// A bulk action authorizes every selected record before it runs any: one
// refused id, anywhere in the selection, and nothing runs. For a row action
// with Bulk and for a BulkAction alike.
func TestBulkAuthorizesEveryIDFirst(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		rules := AuthorizerFunc(func(_ Context, q Query) error {
			if strings.HasPrefix(string(q.Action), "run:") && (q.Record == nil || display(q.Record["id"]) == "3") {
				return ErrForbidden
			}
			return nil
		})
		panel, featured, published := actionPanel(t, db, driver, rules, false, nil)
		h := panel.Handler("/admin")

		for _, name := range []string{"feature", "publish"} {
			for _, ids := range [][]string{{"2", "3"}, {"3", "2"}, {"1", "2", "3"}} {
				if code := post(t, h, "/bulk/articles", url.Values{"action": {name}, "ids": ids}).Code; code != http.StatusForbidden {
					t.Errorf("bulk %s %v with a refused id = %d, want 403", name, ids, code)
				}
			}
			if code := post(t, h, "/bulk/articles", url.Values{"action": {name}, "ids": {"2", "999"}}).Code; code != http.StatusNotFound {
				t.Errorf("bulk %s with an id that does not exist = %d, want 404", name, code)
			}
		}
		if f, p := featured.got(), published.got(); len(f)+len(p) != 0 {
			t.Fatalf("a refused bulk ran: feature %v, publish %v", f, p)
		}
		for _, id := range []string{"1", "2", "3"} {
			if len(runEntries(t, panel, id)) != 0 {
				t.Errorf("a refused bulk audited article %s", id)
			}
		}

		// Allowed, they run.
		if code := post(t, h, "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1", "2"}}).Code; code != http.StatusSeeOther {
			t.Errorf("an allowed bulk = %d", code)
		}
		if p := published.got(); len(p) != 2 {
			t.Errorf("publish ran for %v, want 1 and 2", p)
		}
	})
}

// A row action over the selected rows skips those When refuses, runs the
// rest one by one, and reports each count. The list says so, from integers
// it checks. An id selected twice runs once.
func TestBulkCountsOkFailedAndSkipped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		fail := func(id string) error {
			if id == "3" {
				return errors.New("boom")
			}
			return nil
		}
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, fail)
		h := panel.Handler("/admin")

		res := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"1", "2", "3", "2"}})
		if res.Code != http.StatusSeeOther {
			t.Fatalf("bulk = %d\n%s", res.Code, res.Body.String())
		}
		u, _ := url.Parse(res.Header().Get("Location"))
		if u.Path != "/admin/r/articles" {
			t.Errorf("bulk goes to %s", u.Path)
		}
		q := u.Query()
		if q.Get("ran") != "feature" || q.Get("ok") != "1" || q.Get("failed") != "1" || q.Get("skipped") != "1" {
			t.Errorf("bulk reports %v, want ran=feature ok=1 failed=1 skipped=1", q)
		}
		if got := featured.got(); len(got) != 2 || got[0] != "2" || got[1] != "3" {
			t.Errorf("Run calls %v, want [2 3]", got)
		}

		list := get(t, h, "/r/articles?"+q.Encode()).Body.String()
		if !strings.Contains(list, "Feature: 1 done, 1 failed, 1 skipped.") {
			t.Error("the list does not report the counts")
		}
		for _, query := range []string{
			"ran=feature&ok=abc&failed=0&skipped=0",
			"ran=feature&ok=-1&failed=0&skipped=0",
			"ran=feature&ok=1&failed=0",
			"ran=feature&ok=99999&failed=0&skipped=0",
			"ran=nope&ok=1&failed=0&skipped=0",
			"ran=delete&ok=1&failed=0&skipped=0",
		} {
			if body := get(t, h, "/r/articles?"+query).Body.String(); strings.Contains(body, " done,") || strings.Contains(body, `role="status"`) {
				t.Errorf("?%s reports something", query)
			}
		}

		// A BulkAction runs once for all of them.
		res = post(t, h, "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1", "2"}})
		u, _ = url.Parse(res.Header().Get("Location"))
		if q := u.Query(); q.Get("ran") != "publish" || q.Get("ok") != "2" || q.Get("failed") != "0" || q.Get("skipped") != "0" {
			t.Errorf("a BulkAction reports %v", q)
		}
		if body := get(t, h, "/r/articles?"+u.RawQuery).Body.String(); !strings.Contains(body, "Publish: 2 done, 0 failed, 0 skipped.") {
			t.Error("the list does not report the BulkAction")
		}
	})
}

// Every record an action ran on gets one audit entry: run:<name>, and
// whether it worked. Failures are recorded too, and no error's text, a
// Problem's included. A skipped record has no entry: nothing was done to it.
func TestActionsAreAuditedWithoutErrorText(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		fail := func(id string) error {
			if id == "3" {
				return Problem("AUDIT-PROBLEM-TEXT")
			}
			return nil
		}
		panel, _, _ := actionPanel(t, db, driver, AllowAll, false, fail)
		h := panel.Handler("/admin")

		post(t, h, "/r/articles/2/run/feature", nil)
		post(t, h, "/r/articles/3/run/feature", nil)
		post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"1", "3"}})
		post(t, h, "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1"}})

		want := map[string][]string{"1": {"run:publish ok"}, "2": {"run:feature ok"}, "3": {"run:feature failed", "run:feature failed"}}
		for id, expected := range want {
			entries := runEntries(t, panel, id)
			var got []string
			for _, e := range entries {
				raw, _ := json.Marshal(e.Changes)
				if strings.Contains(string(raw), "AUDIT-PROBLEM") {
					t.Errorf("article %s: the audit holds the error's text: %s", id, raw)
				}
				if len(e.Changes) != 1 || e.Actor != "ops@example.com" {
					t.Errorf("article %s: entry %+v", id, e)
				}
				got = append(got, string(e.Action)+" "+display(e.Changes["result"]))
			}
			if strings.Join(got, ",") != strings.Join(expected, ",") {
				t.Errorf("article %s audited %v, want %v", id, got, expected)
			}
		}

		// The record's history shows the action and its result.
		body := get(t, h, "/r/articles/2").Body.String()
		if !strings.Contains(body, "run:feature") || !strings.Contains(body, "result: ok") {
			t.Error("the history does not show the action")
		}
	})
}

// A ReadOnly resource still runs its actions, row and bulk, for whoever may
// run them, and still never deletes: not one record, not in bulk.
func TestAReadOnlyResourceRunsActionsButNeverDeletes(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, published := actionPanel(t, db, driver, AllowAll, true, nil)
		h := panel.Handler("/admin")

		if res := post(t, h, "/r/articles/2/run/feature", nil); res.Code != http.StatusSeeOther {
			t.Errorf("a row action on a ReadOnly resource = %d, want 303", res.Code)
		}
		if res := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"3"}}); res.Code != http.StatusSeeOther {
			t.Errorf("a bulk row action on a ReadOnly resource = %d, want 303", res.Code)
		}
		if res := post(t, h, "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1"}}); res.Code != http.StatusSeeOther {
			t.Errorf("a BulkAction on a ReadOnly resource = %d, want 303", res.Code)
		}
		if f, p := featured.got(), published.got(); len(f) != 2 || len(p) != 1 {
			t.Errorf("ran feature %v, publish %v", f, p)
		}

		if code := post(t, h, "/bulk/articles", url.Values{"action": {"delete"}, "ids": {"1"}}).Code; code != http.StatusNotFound {
			t.Errorf("a bulk delete on a ReadOnly resource = %d, want 404", code)
		}
		if code := post(t, h, "/r/articles/1/delete", nil).Code; code != http.StatusNotFound {
			t.Errorf("a delete on a ReadOnly resource = %d, want 404", code)
		}
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM articles`).Scan(&n)
		if n != 3 {
			t.Fatalf("%d articles, want 3: a ReadOnly resource lost a row", n)
		}

		// The screens offer the actions, and neither delete nor save.
		record := get(t, h, "/r/articles/2").Body.String()
		if !strings.Contains(record, "/run/feature") || strings.Contains(record, "/delete") || strings.Contains(record, `type="submit">Save`) {
			t.Error("the ReadOnly record's screen offers the wrong things")
		}
		list := get(t, h, "/r/articles").Body.String()
		if !strings.Contains(list, `name="ids"`) || !strings.Contains(list, `value="feature"`) || !strings.Contains(list, `value="publish"`) || strings.Contains(list, `value="delete"`) {
			t.Error("the ReadOnly list does not offer its bulk actions, or offers delete")
		}
	})
}

// The record's screen offers the actions this person may run on it now, and
// no other; the list's bar the bulk ones that some row on the page may be
// given, with a checkbox on the rows that may.
func TestTheScreensOfferOnlyWhatMayRun(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		rules := AuthorizerFunc(func(_ Context, q Query) error {
			switch {
			case q.Action == RunAction("hidden"):
				return ErrForbidden
			case q.Action == RunAction("feature") && (q.Record == nil || display(q.Record["id"]) != "2"):
				return ErrForbidden
			case q.Action == ActionDelete || q.Action == RunAction("publish"):
				return ErrForbidden
			}
			return nil
		})
		panel := New(Config{DB: db, Driver: driver, Authorizer: rules})
		noop := func(Context, string, map[string]any) error { return nil }
		panel.Register(Resource{Model: Article{}, Table: "articles",
			RowActions: []RowAction{
				{Name: "feature", Bulk: true, When: unpublished, Run: noop},
				{Name: "hidden", Run: noop},
				{Name: "never", When: func(Context, map[string]any) bool { return false }, Run: noop},
				{Name: "purge", Label: "Purge it", Danger: true, Confirm: true, Run: noop},
				{Name: "ask", Confirm: true, Question: "Really ask?", Run: noop},
			},
			BulkActions: []BulkAction{{Name: "publish", Run: func(Context, []string) error { return nil }}},
		})
		h := panel.Handler("/admin")

		record := get(t, h, "/r/articles/2").Body.String()
		for _, want := range []string{
			`action="/admin/r/articles/2/run/feature"`,
			`>Feature</button>`,
			`action="/admin/r/articles/2/run/purge" data-confirm="Purge it this Article?"`,
			`<button class="btn btn-danger" type="submit">Purge it</button>`,
			`data-confirm="Really ask?"`,
		} {
			if !strings.Contains(record, want) {
				t.Errorf("the record's screen does not contain %s", want)
			}
		}
		for _, refused := range []string{"/run/hidden", "/run/never", "/run/publish"} {
			if strings.Contains(record, refused) {
				t.Errorf("the record's screen offers %s", refused)
			}
		}
		if strings.Count(record, "data-confirm=") != 2 {
			t.Errorf("the record's screen asks %d questions, want 2 (purge, ask)", strings.Count(record, "data-confirm="))
		}
		if other := get(t, h, "/r/articles/3").Body.String(); strings.Contains(other, "/run/feature") {
			t.Error("a record the person may not run feature on offers it")
		}

		list := get(t, h, "/r/articles").Body.String()
		if !strings.Contains(list, `value="feature"`) || strings.Contains(list, `value="publish"`) || strings.Contains(list, `value="delete"`) {
			t.Errorf("the bulk bar offers the wrong actions")
		}
		if n := strings.Count(list, `name="ids"`); n != 1 || !strings.Contains(list, `name="ids" value="2"`) {
			t.Errorf("%d rows have a checkbox, want article 2's only", n)
		}

		// Nothing to do to any row: no checkboxes and no bar.
		none := New(Config{DB: db, Driver: driver, Authorizer: AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == ActionList || q.Action == ActionView {
				return nil
			}
			return ErrForbidden
		})})
		none.Register(Resource{Model: Article{}, Table: "articles", RowActions: []RowAction{{Name: "feature", Bulk: true, Run: noop}}})
		if list := get(t, none.Handler("/admin"), "/r/articles").Body.String(); strings.Contains(list, `name="ids"`) || strings.Contains(list, "admin.with_selected") || strings.Contains(list, `id="all"`) {
			t.Error("a list with nothing to do to any row offers checkboxes")
		}
	})
}

// A name is 1 to 28 of a-z, 0-9 and _, so that run:<name> fits the audit's
// VARCHAR(32) on MySQL; unique among the resource's actions; not delete; and
// an action needs a Run. Reported by Err and Handler, as every registration
// problem is.
func TestActionNamesAreValidated(t *testing.T) {
	noop := func(Context, string, map[string]any) error { return nil }
	bulkNoop := func(Context, []string) error { return nil }
	long := strings.Repeat("a", MaxActionName)
	for name, resource := range map[string]Resource{
		"empty":        {RowActions: []RowAction{{Name: "", Run: noop}}},
		"upper case":   {RowActions: []RowAction{{Name: "Refund", Run: noop}}},
		"a dash":       {RowActions: []RowAction{{Name: "mark-sent", Run: noop}}},
		"a space":      {RowActions: []RowAction{{Name: "mark sent", Run: noop}}},
		"a slash":      {RowActions: []RowAction{{Name: "a/b", Run: noop}}},
		"not ASCII":    {RowActions: []RowAction{{Name: "återbetala", Run: noop}}},
		"29 bytes":     {RowActions: []RowAction{{Name: long + "a", Run: noop}}},
		"delete":       {RowActions: []RowAction{{Name: "delete", Run: noop}}},
		"no Run":       {RowActions: []RowAction{{Name: "refund"}}},
		"twice":        {RowActions: []RowAction{{Name: "refund", Run: noop}, {Name: "refund", Run: noop}}},
		"row and bulk": {RowActions: []RowAction{{Name: "publish", Run: noop}}, BulkActions: []BulkAction{{Name: "publish", Run: bulkNoop}}},
		"bulk upper":   {BulkActions: []BulkAction{{Name: "Publish", Run: bulkNoop}}},
		"bulk long":    {BulkActions: []BulkAction{{Name: long + "a", Run: bulkNoop}}},
		"bulk delete":  {BulkActions: []BulkAction{{Name: "delete", Run: bulkNoop}}},
		"bulk no Run":  {BulkActions: []BulkAction{{Name: "publish"}}},
		"bulk twice":   {BulkActions: []BulkAction{{Name: "publish", Run: bulkNoop}, {Name: "publish", Run: bulkNoop}}},
	} {
		t.Run(name, func(t *testing.T) {
			resource.Model, resource.Table = Article{}, "articles"
			panel := New(Config{Authorizer: AllowAll}).Register(resource)
			if panel.Err() == nil {
				t.Fatal("Err() = nil")
			}
			if code := get(t, panel.Handler("/admin"), "/r/articles").Code; code != http.StatusInternalServerError {
				t.Errorf("the handler served: %d", code)
			}
		})
	}

	ok := New(Config{Authorizer: AllowAll}).Register(Resource{Model: Article{}, Table: "articles",
		RowActions:  []RowAction{{Name: long, Run: noop}, {Name: "a_1", Run: noop}},
		BulkActions: []BulkAction{{Name: "b2", Run: bulkNoop}},
	})
	if err := ok.Err(); err != nil {
		t.Errorf("valid names refused: %v", err)
	}
}

// The longest name an action may have is audited on every database, MySQL's
// VARCHAR(32) action column included.
func TestTheLongestActionNameIsAudited(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		long := strings.Repeat("z", MaxActionName)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles", RowActions: []RowAction{{
			Name: long, Run: func(Context, string, map[string]any) error { return nil },
		}}})
		if err := panel.Audit().Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		if res := post(t, panel.Handler("/admin"), "/r/articles/2/run/"+long, nil); res.Code != http.StatusSeeOther {
			t.Fatalf("%d", res.Code)
		}
		entries := runEntries(t, panel, "2")
		if len(entries) != 1 || entries[0].Action != RunAction(long) {
			t.Errorf("audited %+v, want one run:%s", entries, long)
		}
		// One byte more would not have fitted.
		err := panel.Audit().Record(context.Background(), Entry{Action: RunAction(long + "z"), Resource: "articles", RecordID: "2"})
		if (driver == "mysql" || driver == "mariadb") && err == nil {
			t.Error("MySQL took a 33-byte action: the limit is not what the column holds")
		}
	})
}

// A BulkAction is checked with RunAction(Name), not ActionUpdate (#172): a
// person who may edit records may not therefore run every bulk action on
// them, and a person who may run one need not be able to edit.
func TestABulkActionNeedsItsRunPermission(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		editor := AuthorizerFunc(func(_ Context, q Query) error {
			if strings.HasPrefix(string(q.Action), "run:") {
				return ErrForbidden
			}
			return nil
		})
		panel, _, published := actionPanel(t, db, driver, editor, false, nil)
		h := panel.Handler("/admin")
		if code := post(t, h, "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1"}}).Code; code != http.StatusForbidden {
			t.Errorf("an editor without run:publish = %d, want 403", code)
		}
		if strings.Contains(get(t, h, "/r/articles").Body.String(), `value="publish"`) {
			t.Error("an editor without run:publish is offered it")
		}
		if got := published.got(); len(got) != 0 {
			t.Fatalf("publish ran for an editor: %v", got)
		}

		// Granted by name, and nothing else written: a function that
		// refused only the writes would grant every run: action too.
		runner := AuthorizerFunc(func(_ Context, q Query) error {
			switch q.Action {
			case ActionList, ActionView, RunAction("publish"):
				return nil
			}
			return ErrForbidden
		})
		panel, _, published = actionPanel(t, db, driver, runner, false, nil)
		h = panel.Handler("/admin")
		if strings.Contains(get(t, h, "/r/articles").Body.String(), `value="publish"`) == false {
			t.Error("a person with run:publish is not offered it")
		}
		if code := post(t, h, "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1"}}).Code; code != http.StatusSeeOther {
			t.Errorf("run:publish without update = %d, want 303", code)
		}
		if got := published.got(); len(got) != 1 {
			t.Errorf("publish ran for %v, want [1]", got)
		}
	})
}

// Cross-origin action posts are refused, row and bulk, whether or not the
// application mounted its own CSRF middleware, and nothing runs.
func TestCrossOriginActionsAreRefused(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, published := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")
		for _, c := range []struct {
			path string
			form url.Values
		}{
			{"/r/articles/2/run/feature", url.Values{}},
			{"/bulk/articles", url.Values{"action": {"feature"}, "ids": {"2"}}},
			{"/bulk/articles", url.Values{"action": {"publish"}, "ids": {"2"}}},
		} {
			r := httptest.NewRequest("POST", c.path, strings.NewReader(c.form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != http.StatusForbidden {
				t.Errorf("cross-origin POST %s = %d, want 403", c.path, rec.Code)
			}
		}
		if f, p := featured.got(), published.got(); len(f)+len(p) != 0 {
			t.Errorf("a cross-origin action ran: %v %v", f, p)
		}
	})
}

// The history keeps a key the panel itself wrote only on the entries that
// carry it: an action's result on a run: entry, never a column of the same
// name on an update past its read permission.
func TestTheHistoryKeepsOnlyItsOwnKeys(t *testing.T) {
	cols := columns{read: map[string]bool{"title": true}}
	entries := readableHistory([]Entry{
		{Action: RunAction("refund"), Changes: map[string]any{"result": "ok", "secret": "x"}},
		{Action: ActionUpdate, Changes: map[string]any{"result": []any{"a", "b"}, "title": []any{"a", "b"}}},
		{Action: ActionUpdate, Changes: map[string]any{"bulk_action": "publish"}},
		{Action: ActionUpdate, Changes: map[string]any{"bulk_action": []any{"a", "b"}, "title": []any{"a", "b"}}},
		{Action: ActionDelete, Changes: map[string]any{"bulk": true}},
		{Action: ActionDelete, Changes: map[string]any{"bulk": "x", "title": "y"}},
		{Action: RunAction("refund"), Changes: map[string]any{"result": "ok", "note": "ok"}},
		{Action: ActionUpdate, Changes: map[string]any{"bulk_action": "publish", "title": []any{"a", "b"}}},
	}, cols)
	want := []string{"result", "title", "bulk_action", "title", "bulk", "title", "result", "title"}
	for i, e := range entries {
		var keys []string
		for k := range e.Changes {
			keys = append(keys, k)
		}
		if len(keys) != 1 || keys[0] != want[i] {
			t.Errorf("entry %d (%s) keeps %v, want [%s]", i, e.Action, keys, want[i])
		}
	}
}

// Another spelling of a key the database reads as the same one ("02", " 2",
// "+2") is the same record: a bulk runs it once, and every entry the panel
// writes for it, from an action, an update or a delete, is filed under the
// record's own key, where its history looks.
func TestAnIDIsTheRecordsOwnKey(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")

		res := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"2", "02", "+2", " 2"}})
		if res.Code != http.StatusSeeOther || !strings.Contains(res.Header().Get("Location"), "ok=1&") {
			t.Errorf("a bulk of one record under four spellings = %d %s, want ok=1", res.Code, res.Header().Get("Location"))
		}
		if got := featured.got(); len(got) != 1 || got[0] != "2" {
			t.Fatalf("Run got %q, want [2] once", got)
		}

		res = post(t, h, "/r/articles/02/run/feature", nil)
		if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/admin/r/articles/2?ran=feature" {
			t.Errorf("/r/articles/02/run/feature = %d %q, want a 303 to the record's own key", res.Code, res.Header().Get("Location"))
		}
		if got := featured.got(); len(got) != 2 || got[1] != "2" {
			t.Errorf("Run got %q, want the second run for id 2", got)
		}
		if n := len(runEntries(t, panel, "2")); n != 2 {
			t.Errorf("article 2's history has %d run entries, want 2", n)
		}
		if n := len(runEntries(t, panel, "02")); n != 0 {
			t.Errorf("%d run entries are filed under 02", n)
		}

		if code := post(t, h, "/r/articles/03", url.Values{"title": {"Renamed"}}).Code; code != http.StatusSeeOther {
			t.Fatalf("update of 03 = %d", code)
		}
		if code := post(t, h, "/r/articles/+3/delete", nil).Code; code != http.StatusSeeOther {
			t.Fatalf("delete of +3 = %d", code)
		}
		entries, err := panel.Audit().For(context.Background(), "articles", "3", 20)
		if err != nil {
			t.Fatal(err)
		}
		var actions []Action
		for _, e := range entries {
			actions = append(actions, e.Action)
		}
		if len(actions) != 2 {
			t.Errorf("article 3's history has %v, want its update and its delete", actions)
		}
	})
}

// A key the database cannot read as one (a word for an integer key, on
// PostgreSQL) is a record that does not exist: 404, and none of the
// database's words.
func TestAKeyTheDatabaseCannotReadIs404(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")
		for _, res := range []*httptest.ResponseRecorder{
			post(t, h, "/r/articles/abc/run/feature", nil),
			post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"abc"}}),
			post(t, h, "/bulk/articles", url.Values{"action": {"delete"}, "ids": {"abc"}}),
			get(t, h, "/r/articles/abc"),
			post(t, h, "/r/articles/abc", url.Values{"title": {"x"}}),
			post(t, h, "/r/articles/abc/delete", nil),
		} {
			if res.Code != http.StatusNotFound || strings.TrimSpace(res.Body.String()) != "404 page not found" {
				t.Errorf("an unreadable key = %d %q, want a plain 404", res.Code, strings.TrimSpace(res.Body.String()))
			}
		}
		if got := featured.got(); len(got) != 0 {
			t.Errorf("Run got %q", got)
		}
	})
}

// A BulkAction that fails counts every row as failed, and audits each one
// as failed.
func TestAFailedBulkActionIsCountedAndAuditedAsFailed(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles",
			BulkActions: []BulkAction{{Name: "publish", Run: func(Context, []string) error { return errors.New("index down") }}}},
			Resource{Model: Author{}, Table: "authors"})
		if err := panel.Audit().Migrate(context.Background()); err != nil {
			t.Fatal(err)
		}
		res := post(t, panel.Handler("/admin"), "/bulk/articles", url.Values{"action": {"publish"}, "ids": {"1", "2"}})
		if loc := res.Header().Get("Location"); !strings.Contains(loc, "failed=2") || !strings.Contains(loc, "ok=0") {
			t.Errorf("a failed bulk action redirects to %q, want ok=0 and failed=2", loc)
		}
		for _, id := range []string{"1", "2"} {
			entries := runEntries(t, panel, id)
			if len(entries) != 1 || entries[0].Changes["result"] != "failed" {
				t.Errorf("article %s's run entries = %v, want one failed", id, entries)
			}
		}
	})
}

// The bulk form is read from the body: an action or ids in the URL are not
// the form, whoever's link it is.
func TestBulkReadsOnlyTheBody(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")
		if code := post(t, h, "/bulk/articles?action=feature", url.Values{"ids": {"2"}}).Code; code != http.StatusNotFound {
			t.Errorf("an action in the URL = %d, want 404", code)
		}
		post(t, h, "/bulk/articles?ids=3", url.Values{"action": {"feature"}, "ids": {"2"}})
		if got := featured.got(); len(got) != 1 || got[0] != "2" {
			t.Errorf("Run got %q, want only the body's 2", got)
		}
	})
}

// More than a page of distinct ids is refused before any of them is looked
// up or authorized; the same id posted more often than that is one id.
func TestBulkRefusesMoreThanAPageBeforeAnyWork(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		var asked sync.Map
		counting := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Record != nil {
				asked.Store(display(q.Record["id"]), true)
			}
			return nil
		})
		panel, featured, _ := actionPanel(t, db, driver, counting, false, nil)
		h := panel.Handler("/admin")

		many := make([]string, 0, MaxPerPage+1)
		for i := 1; i <= MaxPerPage+1; i++ {
			many = append(many, fmt.Sprint(i))
		}
		if code := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": many}).Code; code != http.StatusNotFound {
			t.Errorf("%d ids = %d, want 404", len(many), code)
		}
		asked.Range(func(k, _ any) bool {
			t.Errorf("record %v was authorized for a bulk of too many ids", k)
			return true
		})

		same := make([]string, MaxPerPage+1)
		for i := range same {
			same[i] = "2"
		}
		if code := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": same}).Code; code != http.StatusSeeOther {
			t.Errorf("one id %d times = %d, want it run once", len(same), code)
		}
		if got := featured.got(); len(got) != 1 {
			t.Errorf("Run got %q, want one run", got)
		}
	})
}

// The bulk bar draws a Danger row action as one.
func TestTheBulkBarDrawsDanger(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		if driver != "sqlite" {
			t.Skip("the markup is the same on every database")
		}
		seed(t, db, driver)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles",
			RowActions: []RowAction{{Name: "scrap", Label: "Scrap", Danger: true, Bulk: true,
				Run: func(Context, string, map[string]any) error { return nil }}}},
			Resource{Model: Author{}, Table: "authors"})
		body := get(t, panel.Handler("/admin"), "/r/articles").Body.String()
		if !strings.Contains(body, `btn-danger" type="submit" name="action" value="scrap"`) {
			t.Errorf("the bulk bar's Scrap is not drawn as a danger:\n%s", body)
		}
	})
}

// ?ran= is for the record it ran on: the create screen says nothing.
func TestTheCreateScreenReportsNoRun(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		if driver != "sqlite" {
			t.Skip("no database question")
		}
		seed(t, db, driver)
		panel, _, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		if body := get(t, panel.Handler("/admin"), "/r/articles/new?ran=feature").Body.String(); strings.Contains(body, "Feature: done.") {
			t.Error("the create screen reports a run")
		}
	})
}

// A history key is the panel's own only in the shape the panel writes it:
// a column of that name, refused to the reader, is still refused.
func TestTheHistoryKeepsOnlyItsOwnShapes(t *testing.T) {
	cols := columns{read: map[string]bool{"title": true}}
	entries := readableHistory([]Entry{
		{Action: ActionUpdate, Changes: map[string]any{"bulk_action": []any{"secret-old", "secret-new"}}},
		{Action: ActionDelete, Changes: map[string]any{"bulk": []any{"secret-old", nil}}},
		{Action: ActionDelete, Changes: map[string]any{"bulk": false}},
		{Action: RunAction("x"), Changes: map[string]any{"result": []any{"secret-old", "secret-new"}}},
		{Action: RunAction("x"), Changes: map[string]any{"result": "secret"}},
	}, cols)
	for i, e := range entries {
		if len(e.Changes) != 0 {
			t.Errorf("entry %d (%s) shows a refused column: %s", i, e.Action, e.Summary())
		}
	}
}

// The authorizer in docs/admin.md's examples refuses an action it does not
// name: written the obvious way (refuse what is forbidden, allow the rest),
// every run: action would be granted to everyone the function lets in.
func TestTheDocumentedAuthorizersRefuseActions(t *testing.T) {
	doc, err := os.ReadFile("../docs/admin.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(doc), "```go")
	found := 0
	for _, block := range blocks[1:] {
		code, _, _ := strings.Cut(block, "```")
		if !strings.Contains(code, "admin.AuthorizerFunc(") {
			continue
		}
		found++
		if !strings.Contains(code, `strings.HasPrefix(string(q.Action), "run:")`) {
			t.Errorf("an AuthorizerFunc example in docs/admin.md does not refuse run: actions:\n%s", code)
		}
	}
	if found == 0 {
		t.Fatal("no AuthorizerFunc example in docs/admin.md")
	}

	// The organisation example, as the docs write it.
	currentOrg := func(Context) any { return int64(1) }
	documented := AuthorizerFunc(func(ctx Context, q Query) error {
		if q.Record != nil && q.Record["organization_id"] != currentOrg(ctx) {
			return ErrForbidden
		}
		if strings.HasPrefix(string(q.Action), "run:") && q.Action != RunAction("publish") {
			return ErrForbidden
		}
		return nil
	})
	bg := Context{Context: context.Background()}
	record := map[string]any{"organization_id": int64(1)}
	if err := documented.Allow(bg, Query{Action: RunAction("refund"), Record: record}); !errors.Is(err, ErrForbidden) {
		t.Errorf("run:refund = %v, want ErrForbidden", err)
	}
	if err := documented.Allow(bg, Query{Action: RunAction("publish"), Record: record}); err != nil {
		t.Errorf("run:publish = %v, want it granted", err)
	}
	if err := documented.Allow(bg, Query{Action: ActionUpdate, Record: record}); err != nil {
		t.Errorf("update = %v, want it allowed", err)
	}
}

// RoleAuthorizer refuses a run: action its map does not name, and says so
// in the log once per action, so a bulk action that stopped working after
// the upgrade is not a mystery.
func TestRoleAuthorizerLogsAnUnmappedActionOnce(t *testing.T) {
	logs := captureSlog(t)

	bg := Context{Context: context.Background()}
	signedIn := func(Context) (string, string, error) { return "org", "acct", nil }
	roles := RoleAuthorizer(nil, nil, signedIn, DefaultPermissions())
	for range 3 {
		if err := roles.Allow(bg, Query{Action: RunAction("publish")}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("an unmapped run:publish = %v", err)
		}
	}
	_ = roles.Allow(bg, Query{Action: RunAction("refund")})
	_ = roles.Allow(bg, Query{Action: "export"})

	anonymous := RoleAuthorizer(nil, nil, func(Context) (string, string, error) { return "", "", ErrUnauthenticated }, DefaultPermissions())
	_ = anonymous.Allow(bg, Query{Action: RunAction("scrap")})

	got := logs.String()
	if n := strings.Count(got, "admin: run:publish is not in the permissions map"); n != 1 {
		t.Errorf("run:publish is logged %d times, want once:\n%s", n, got)
	}
	if !strings.Contains(got, "admin: run:refund is not in the permissions map") {
		t.Errorf("run:refund is not logged:\n%s", got)
	}
	if strings.Contains(got, "export") || strings.Contains(got, "scrap") {
		t.Errorf("logged something other than a signed-in person's run: action:\n%s", got)
	}
}

// Status is a read-only line on the record's screen, for what its columns
// do not say: shown escaped, on the screen a Problem redraws too, and not
// on the create screen.
func TestTheRecordScreenShowsItsStatus(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		if driver != "sqlite" {
			t.Skip("the markup is the same on every database")
		}
		seed(t, db, driver)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles",
			Status: func(_ Context, record map[string]any) string {
				return "Refund <pending> for " + display(record["id"])
			},
			RowActions: []RowAction{{Name: "nope", Run: func(Context, string, map[string]any) error { return Problem("No.") }}}},
			Resource{Model: Author{}, Table: "authors"})
		h := panel.Handler("/admin")
		want := `<p class="status">Refund &lt;pending&gt; for 2</p>`
		if body := get(t, h, "/r/articles/2").Body.String(); !strings.Contains(body, want) {
			t.Errorf("the record's screen has no status line %s:\n%s", want, body)
		}
		if body := post(t, h, "/r/articles/2/run/nope", nil).Body.String(); !strings.Contains(body, want) {
			t.Errorf("the screen a Problem redraws has no status line")
		}
		if body := get(t, h, "/r/articles/new").Body.String(); strings.Contains(body, `class="status"`) {
			t.Errorf("the create screen has a status line")
		}
	})
}

// A bulk runs and audits each record under the key the database holds,
// whichever spelling was posted.
func TestABulkUsesTheStoredKeyNotThePostedSpelling(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		res := post(t, panel.Handler("/admin"), "/bulk/articles", url.Values{"action": {"feature"}, "ids": {"02", "+3"}})
		if loc := res.Header().Get("Location"); !strings.Contains(loc, "ok=2&") {
			t.Errorf("a bulk of 02 and +3 redirects to %q, want ok=2", loc)
		}
		if got := featured.got(); len(got) != 2 || got[0] != "2" || got[1] != "3" {
			t.Errorf("Run got %q, want [2 3]", got)
		}
		for _, id := range []string{"2", "3"} {
			if n := len(runEntries(t, panel, id)); n != 1 {
				t.Errorf("article %s's history has %d run entries, want 1", id, n)
			}
		}
	})
}

// MaxPerPage different ids are a page, and one more is not: here as
// spellings of one record ("2", "02", "002", ...), which every database
// finds, so the page runs it once.
func TestBulkTakesExactlyAPage(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")
		spellings := make([]string, 0, MaxPerPage+1)
		for i := 0; i <= MaxPerPage; i++ {
			spellings = append(spellings, strings.Repeat("0", i)+"2")
		}
		if res := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": spellings[:MaxPerPage]}); res.Code != http.StatusSeeOther {
			t.Errorf("%d ids = %d, want them run", MaxPerPage, res.Code)
		}
		if got := featured.got(); len(got) != 1 || got[0] != "2" {
			t.Errorf("Run got %q, want article 2 once", got)
		}
		if code := post(t, h, "/bulk/articles", url.Values{"action": {"feature"}, "ids": spellings}).Code; code != http.StatusNotFound {
			t.Errorf("%d ids = %d, want 404", MaxPerPage+1, code)
		}
		if got := featured.got(); len(got) != 1 {
			t.Errorf("Run got %q after the refused bulk", got)
		}
	})
}

// A database that fails for another reason than the key (here, a table
// that is not there) is a server error, not a record that does not exist,
// and its words are not shown.
func TestADatabaseFailureIsNotNotFound(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles_gone", Name: "gone",
			RowActions: []RowAction{{Name: "ping", Bulk: true, Run: func(Context, string, map[string]any) error { return nil }}}},
			Resource{Model: Author{}, Table: "authors"})
		h := panel.Handler("/admin")
		for _, res := range []*httptest.ResponseRecorder{
			get(t, h, "/r/gone/1"),
			post(t, h, "/r/gone/1", url.Values{"title": {"x"}}),
			post(t, h, "/r/gone/1/delete", nil),
			post(t, h, "/r/gone/1/run/ping", nil),
			post(t, h, "/bulk/gone", url.Values{"action": {"ping"}, "ids": {"1"}}),
		} {
			if res.Code != http.StatusInternalServerError || strings.TrimSpace(res.Body.String()) != "500 internal server error" {
				t.Errorf("a failing database = %d %q, want a plain 500", res.Code, strings.TrimSpace(res.Body.String()))
			}
		}
	})
}

// A form Go cannot read (more parameters than it parses, or a body over
// the server's limit) is 400 or 413, and none of Go's words.
func TestAFormThatCannotBeReadIsABadRequest(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		if driver != "sqlite" {
			t.Skip("no database question")
		}
		seed(t, db, driver)
		panel, featured, _ := actionPanel(t, db, driver, AllowAll, false, nil)
		h := panel.Handler("/admin")
		var many strings.Builder
		many.WriteString("action=feature&title=x")
		for i := 0; i < 10010; i++ {
			fmt.Fprintf(&many, "&ids=%d", i)
		}
		send := func(h http.Handler, path, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest("POST", path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec
		}
		for _, path := range []string{"/bulk/articles", "/r/articles", "/r/articles/2"} {
			res := send(h, path, many.String())
			if res.Code != http.StatusBadRequest || strings.TrimSpace(res.Body.String()) != "400 bad request" {
				t.Errorf("POST %s with too many parameters = %d %q, want a plain 400", path, res.Code, strings.TrimSpace(res.Body.String()))
			}
			res = send(http.MaxBytesHandler(h, 64), path, "title="+strings.Repeat("x", 200))
			if res.Code != http.StatusRequestEntityTooLarge || strings.TrimSpace(res.Body.String()) != "413 request entity too large" {
				t.Errorf("POST %s over the limit = %d %q, want a plain 413", path, res.Code, strings.TrimSpace(res.Body.String()))
			}
		}
		if got := featured.got(); len(got) != 0 {
			t.Errorf("Run got %q", got)
		}
	})
}

// Every way PostgreSQL refuses a key's value is a record that does not
// exist: invalid input (22P02), out of range for the type (22003), and for
// a time key a malformed (22007) or impossible (22008) time.
func TestEveryKeyTheDatabaseRefusesIs404(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles"},
			Resource{Model: Article{}, Table: "articles", Name: "dated", PrimaryKey: "created_at"},
			Resource{Model: Author{}, Table: "authors"})
		h := panel.Handler("/admin")
		for _, path := range []string{
			"/r/articles/abc",                  // 22P02
			"/r/articles/99999999999999999999", // 22003
			"/r/dated/not-a-time",              // 22007
			"/r/dated/2026-13-45",              // 22008
		} {
			res := get(t, h, path)
			if res.Code != http.StatusNotFound || strings.TrimSpace(res.Body.String()) != "404 page not found" {
				t.Errorf("GET %s = %d %q, want a plain 404", path, res.Code, strings.TrimSpace(res.Body.String()))
			}
		}
	})
}

// A multipart body cut short is a form that cannot be read: 400, and
// nothing saved.
func TestATruncatedMultipartIsABadRequest(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		if driver != "sqlite" {
			t.Skip("no database question")
		}
		seed(t, db, driver)
		panel := New(Config{DB: db, Driver: driver, Authorizer: AllowAll})
		panel.Register(Resource{Model: Article{}, Table: "articles"}, Resource{Model: Author{}, Table: "authors"})
		h := panel.Handler("/admin")
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("title", "Cut short")
		_ = mw.WriteField("body", strings.Repeat("x", 4096))
		_ = mw.Close()
		cut := body.Bytes()[:body.Len()/2]
		for _, path := range []string{"/r/articles/2", "/r/articles"} {
			r := httptest.NewRequest("POST", path, bytes.NewReader(cut))
			r.Header.Set("Content-Type", mw.FormDataContentType())
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			res := httptest.NewRecorder()
			h.ServeHTTP(res, r)
			if res.Code != http.StatusBadRequest || strings.TrimSpace(res.Body.String()) != "400 bad request" {
				t.Errorf("POST %s with a truncated multipart = %d %q, want a plain 400", path, res.Code, strings.TrimSpace(res.Body.String()))
			}
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM articles WHERE title = 'Cut short'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d articles saved from a truncated form (%v)", n, err)
		}
	})
}

// ?ran= is a link anybody can send. It reports an action as done only to
// someone who may run that action on that record, and a bulk action only to
// someone the list offers it to: anyone else sees nothing (#302).
func TestRanSaysNothingToSomeoneWhoMayNotRunTheAction(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)
		rules := AuthorizerFunc(func(_ Context, q Query) error {
			if q.Action == RunAction("feature") {
				return ErrForbidden
			}
			return nil
		})
		panel, _, _ := actionPanel(t, db, driver, rules, false, nil)
		h := panel.Handler("/admin")

		if body := get(t, h, "/r/articles/2?ran=feature").Body.String(); strings.Contains(body, "Feature: done.") || strings.Contains(body, `role="status"`) {
			t.Error("the record's screen says Feature ran to someone who may not run it")
		}
		if body := get(t, h, "/r/articles?ran=feature&ok=2&failed=0&skipped=0").Body.String(); strings.Contains(body, " done,") || strings.Contains(body, `role="status"`) {
			t.Error("the list reports a bulk Feature to someone it does not offer it to")
		}
	})
}
