package tjo_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/clock"
	"github.com/jimmitjoo/tjo/tjotest"
)

// A reset token valid for an hour works now and is refused once the
// application's clock has moved two hours on, through the router, without the
// test waiting two hours.
func TestTravellingExpiresAResetToken(t *testing.T) {
	app := tjotest.New(t)
	ctx := context.Background()
	store := auth.NewSQLResetStore(app.Data.DB.Pool, auth.DialectSQLite)
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	issue := func() string {
		tok, err := auth.NewResetToken("user-1", auth.PurposePasswordReset, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(ctx, tok); err != nil {
			t.Fatal(err)
		}
		return tok.PlainText
	}
	app.Router().Get("/redeem/{token}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth.Redeem(r.Context(), store, r.PathValue("token"), auth.PurposePasswordReset); err != nil {
			w.WriteHeader(http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if res := app.Get("/redeem/" + issue()); res.Code != http.StatusNoContent {
		t.Fatalf("a fresh token answered %d", res.Code)
	}

	stale := issue()
	app.Travel(2 * time.Hour)
	if res := app.Get("/redeem/" + stale); res.Code != http.StatusGone {
		t.Fatalf("a token two hours past its hour answered %d", res.Code)
	}
}

func TestClockFromContext(t *testing.T) {
	frozen := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	ctx := clock.With(context.Background(), func() time.Time { return frozen })
	if got := clock.Now(ctx); !got.Equal(frozen) {
		t.Fatalf("Now = %v", got)
	}
	if got := clock.Now(context.Background()); time.Since(got) > time.Second {
		t.Fatalf("without a clock Now = %v, want the real time", got)
	}
}

// A cache entry with a minute to live is gone after the application's clock
// moves two minutes on.
func TestTravellingExpiresACacheEntry(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) {
		base := g.Env
		g.Env = func(key string) (string, bool) {
			if key == "CACHE" {
				return "database", true
			}
			return base(key)
		}
	})
	ctx := context.Background()
	if err := app.Data.Cache.Set(ctx, "greeting", "hej", 60); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Data.Cache.Get(ctx, "greeting"); err != nil {
		t.Fatalf("a fresh entry: %v", err)
	}
	app.Travel(2 * time.Minute)
	if _, err := app.Data.Cache.Get(ctx, "greeting"); !errors.Is(err, cache.ErrNotFound) {
		t.Fatalf("an expired entry: err = %v", err)
	}
}
