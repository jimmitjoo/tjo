package tjotest_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/email"
	"github.com/jimmitjoo/tjo/tjotest"
)

// A session value written by a POST and read by a later GET proves the whole
// path: the router's session middleware, the cookie the client kept, and the
// CSRF token the POST carried.
func TestRequestsGoThroughTheRouterWithASession(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Post("/name", func(w http.ResponseWriter, r *http.Request) {
		app.HTTP.Session.Put(r.Context(), "name", r.PostFormValue("name"))
		w.WriteHeader(http.StatusNoContent)
	})
	app.Router().Get("/name", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(app.HTTP.Session.GetString(r.Context(), "name")))
	})

	if res := app.Post("/name", url.Values{"name": {"Ada"}}); res.Code != http.StatusNoContent {
		t.Fatalf("POST answered %d: %s", res.Code, res.Body)
	}
	if got := app.Get("/name").Body.String(); got != "Ada" {
		t.Errorf("GET read %q from the session, want Ada", got)
	}
}

// Without the token the router refuses the POST, which only happens if the
// request really went through the CSRF middleware.
func TestPostWithoutTheTokenIsRefused(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Post("/thing", func(w http.ResponseWriter, r *http.Request) {})

	if res := app.Do(httptest.NewRequest(http.MethodPost, "/thing", nil)); res.Code != http.StatusForbidden {
		t.Errorf("POST without a token answered %d, want 403", res.Code)
	}
}

func TestMailAndSMSAreCaptured(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Get("/notify", func(w http.ResponseWriter, r *http.Request) {
		// The way the generated auth handlers send: a message on Jobs, then
		// a wait for its Result.
		app.Background.Mail.Jobs <- email.Message{To: "ada@example.com", Subject: "Hello"}
		if res := <-app.Background.Mail.Results; res.Error != nil {
			t.Error(res.Error)
		}
		if err := app.Background.SMS.Send("+4670000000", "Hello", false); err != nil {
			t.Error(err)
		}
	})

	app.Get("/notify")

	if mails := app.Mails(); len(mails) != 1 || mails[0].To != "ada@example.com" {
		t.Errorf("mails = %+v", mails)
	}
	if texts := app.Texts(); len(texts) != 1 || texts[0].To != "+4670000000" {
		t.Errorf("texts = %+v", texts)
	}
}

func TestMigrationsRunOnTheFreshDatabase(t *testing.T) {
	app := tjotest.New(t, func(a *tjo.Tjo) {
		a.Migrations = fstest.MapFS{
			"1_things.up.sql":   {Data: []byte(`CREATE TABLE things (id INTEGER PRIMARY KEY);`)},
			"1_things.down.sql": {Data: []byte(`DROP TABLE things;`)},
		}
	})

	if _, err := app.Data.DB.Pool.Exec(`INSERT INTO things (id) VALUES (1)`); err != nil {
		t.Errorf("the migration did not run: %v", err)
	}
}
