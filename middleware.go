package tjo

import (
	"net/http"
	"strings"
	"sync"
)

func (g *Tjo) SessionLoad(next http.Handler) http.Handler {
	if g.Logging != nil && g.Logging.Info != nil {
		g.Logging.Info.Println("SessionLoad called")
	}
	return g.HTTP.Session.LoadAndSave(next)
}

// CrossOriginProtection rejects non-safe cross-origin browser requests using
// Sec-Fetch-Site, falling back to comparing Origin against Host.
//
// This sits in front of NoSurf rather than replacing it, and the distinction
// matters. Token CSRF only protects a form the application remembered to put a
// token in; this protects every state-changing request whether the template
// author got it right or not. Conversely this deliberately allows requests
// carrying neither Sec-Fetch-Site nor Origin, because they are either
// same-origin or not from a browser at all -- so it is not a replacement for
// tokens either. The two cover different halves.
//
// Trusted origins are app.HTTP.Security.AllowedOrigins, the list the CORS
// layer answers from, which New fills from CORS_ALLOWED_ORIGINS. It used to
// read the variable for itself, and that made two lists: an application that
// set AllowedOrigins in code got a preflight that passed and a PATCH that was
// rejected here. Like the security layer it reads the list at the first
// request, so a change made after New is seen.
func (g *Tjo) CrossOriginProtection(next http.Handler) http.Handler {
	var (
		once    sync.Once
		handler http.Handler
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { handler = g.crossOriginProtection(next) })
		handler.ServeHTTP(w, r)
	})
}

func (g *Tjo) crossOriginProtection(next http.Handler) http.Handler {
	protection := http.NewCrossOriginProtection()

	var origins []string
	if g.HTTP != nil {
		origins = g.HTTP.Security.AllowedOrigins
	}
	for _, origin := range origins {
		if err := protection.AddTrustedOrigin(origin); err != nil && g.Logging != nil && g.Logging.Error != nil {
			// A malformed entry is a configuration error, not a reason to
			// serve without the origin allowed. Say so rather than swallowing
			// it: CORS_ALLOWED_ORIGINS being silently ignored was issue #16.
			g.Logging.Error.Printf("allowed origins: ignoring %q: %v", origin, err)
		}
	}

	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept"), "application/json") ||
			r.Header.Get("X-Requested-With") == "XMLHttpRequest" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"cross-origin request rejected","code":"CSRF_ERROR"}`))
			return
		}
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
	}))

	return protection.Handler(next)
}

// NoSurf is retained as an alias for CSRF so applications that mounted it
// directly keep working. It no longer uses nosurf; see csrf.go.
//
// Deprecated: use CSRF.
func (g *Tjo) NoSurf(next http.Handler) http.Handler {
	return g.CSRF(next)
}
