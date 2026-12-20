package tjo

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"mime"
	"net"
	"net/http"
	"strings"

	"github.com/alexedwards/scs/v2"
)

// Session-backed CSRF tokens, replacing nosurf.
//
// nosurf is not abandoned but it is thin: its design predates Sec-Fetch-Site
// entirely, and v1.1.1 shipped a same-origin check that compared r.URL.Scheme,
// which is empty on a server-side request, so it never ran at all
// (CVE-2025-46721). v0.8.0 upgraded rather than replaced it, because writing new
// token code during a security release -- in the area that had already produced
// three advisories -- was the wrong trade at the time.
//
// The replacement is small because the session is already on every request that
// has a token. A token stored in the session and compared against the submitted
// one needs no masking: the double-submit-cookie pattern's complexity exists to
// defend a token the client can read and modify, which is not the situation
// here.
//
// This sits behind CrossOriginProtection, which is the primary gate. The two
// cover different halves and neither subsumes the other -- see middleware.go.

const (
	csrfSessionKey = "_csrf_token"
	csrfFormField  = "csrf_token"
	csrfHeader     = "X-CSRF-Token"
	csrfTokenBytes = 32
)

// csrfSafeMethods never carry state changes, so they are never checked. This
// is the same list every implementation uses, and the reason applications must
// not perform state changes on GET.
var csrfSafeMethods = map[string]bool{
	http.MethodGet:     true,
	http.MethodHead:    true,
	http.MethodOptions: true,
	http.MethodTrace:   true,
}

// CSRFToken returns the token for this request's session, creating one if
// needed. Templates render it; AJAX clients read it from the response header.
func CSRFToken(session *scs.SessionManager, r *http.Request) string {
	if session == nil {
		return ""
	}

	if tok := session.GetString(r.Context(), csrfSessionKey); tok != "" {
		return tok
	}

	buf := make([]byte, csrfTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand does not fail on any supported platform; returning an
		// empty token here would silently disable protection, so this refuses
		// to produce one at all and the check below rejects the request.
		return ""
	}

	tok := base64.RawURLEncoding.EncodeToString(buf)
	session.Put(r.Context(), csrfSessionKey, tok)
	return tok
}

// RotateCSRFToken issues a fresh token, discarding the previous one.
//
// Call it whenever the session's identity changes. `tjo make auth` renews the
// session ID on login and after 2FA verification; a token that survived that
// rotation would outlive the anonymous session it was minted for.
func RotateCSRFToken(session *scs.SessionManager, r *http.Request) {
	if session == nil {
		return
	}
	session.Remove(r.Context(), csrfSessionKey)
	CSRFToken(session, r)
}

// csrfHeaderWriter defers setting X-CSRF-Token until the response headers are
// about to be written, so a handler that calls RotateCSRFToken (such as login
// or 2FA verification) publishes the new token rather than the pre-rotation
// value. Unwrap preserves http.ResponseController access to Flusher, Hijacker
// and write deadlines (used by sse and websocket).
type csrfHeaderWriter struct {
	http.ResponseWriter
	session     *scs.SessionManager
	req         *http.Request
	wroteHeader bool
}

func (w *csrfHeaderWriter) writeCSRFHeader() {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if w.session == nil {
		return
	}
	// Read with GetString rather than CSRFToken: if the handler called
	// session.Destroy (e.g. logout), calling CSRFToken would call session.Put
	// and resurrect the destroyed session.
	if tok := w.session.GetString(w.req.Context(), csrfSessionKey); tok != "" {
		w.Header().Set(csrfHeader, tok)
	}
}

func (w *csrfHeaderWriter) WriteHeader(code int) {
	w.writeCSRFHeader()
	w.ResponseWriter.WriteHeader(code)
}

func (w *csrfHeaderWriter) Write(p []byte) (int, error) {
	w.writeCSRFHeader()
	return w.ResponseWriter.Write(p)
}

// Flush forwards direct w.(http.Flusher) assertions (not just
// http.ResponseController callers), ensuring X-CSRF-Token is set before the
// response flushes.
func (w *csrfHeaderWriter) Flush() {
	w.writeCSRFHeader()
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack forwards direct w.(http.Hijacker) assertions such as
// gorilla/websocket's Upgrader.Upgrade, which does not unwrap through
// http.ResponseController.
func (w *csrfHeaderWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wroteHeader = true
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *csrfHeaderWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// CSRF verifies the submitted token against the session's.
//
// It publishes the token as a response header from inside the handler chain
// rather than around it. That distinction was a real bug: reading the token
// from a wrapper outside the CSRF middleware always yielded "", which left AJAX
// and SPA clients with no way to obtain one. Deferring the header write via
// csrfHeaderWriter ensures a handler that rotates the token publishes the new
// value on its own response.
func (g *Tjo) CSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session := g.HTTP.Session

		token := CSRFToken(session, r)
		cw := &csrfHeaderWriter{
			ResponseWriter: w,
			session:        session,
			req:            r,
		}

		if csrfSafeMethods[r.Method] || g.csrfExempt(r) {
			next.ServeHTTP(cw, r)
			cw.writeCSRFHeader()
			return
		}

		submitted := r.Header.Get(csrfHeader)
		if submitted == "" {
			// ParseForm consumes the body. Doing it here means a handler that
			// calls it again sees the parsed values rather than an empty form,
			// which is how the sanitised-output bug in #22 presented.
			//
			// For multipart bodies ParseForm leaves r.PostForm empty but
			// non-nil, so PostFormValue would never parse the body and every
			// upload form was refused (#241). Parse it here instead. Memory
			// use is bounded by csrfMultipartMemory (larger files spill to
			// temporary files) and the body size by the MaxRequestBytes layer
			// mounted ahead of this middleware. A streaming handler that reads
			// r.MultipartReader itself must send the token in X-CSRF-Token.
			var err error
			if isMultipartForm(r) {
				parsedHere := r.MultipartForm == nil
				err = r.ParseMultipartForm(csrfMultipartMemory)
				// net/http only removes spilled files for the request it
				// created, and this is a copy (SessionLoad calls
				// WithContext), so remove them here once the handler is done.
				// A form an earlier layer parsed is that layer's to remove.
				if form := r.MultipartForm; parsedHere && form != nil {
					defer func() { _ = form.RemoveAll() }()
				}
			} else {
				err = r.ParseForm()
			}
			// A chunked body over the size cap is only discovered here. Say
			// so, as RequestSizeMiddleware does for a known Content-Length,
			// rather than blaming the token.
			if maxErr := (*http.MaxBytesError)(nil); errors.As(err, &maxErr) {
				http.Error(cw, "Request too large", http.StatusRequestEntityTooLarge)
				return
			}
			submitted = r.PostFormValue(csrfFormField)
		}

		if token == "" || submitted == "" ||
			subtle.ConstantTimeCompare([]byte(token), []byte(submitted)) != 1 {
			g.csrfFailed(cw, r)
			return
		}

		next.ServeHTTP(cw, r)
		cw.writeCSRFHeader()
	})
}

// csrfMultipartMemory is how much of a multipart body is held in memory while
// reading the token; the rest spills to temporary files. It matches net/http's
// default for FormFile. A variable only so tests can force a spill.
var csrfMultipartMemory int64 = 32 << 20

// isMultipartForm reports whether r carries a multipart/form-data body.
func isMultipartForm(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "multipart/form-data"
}

// ExemptCSRF exempts exact request paths (such as inbound webhook receivers
// like "/webhooks/stripe") from token CSRF checking. Exempt paths remain
// covered by CrossOriginProtection and must enforce their own request
// authentication (for example HMAC signature verification).
func (g *Tjo) ExemptCSRF(paths ...string) {
	g.csrfExemptMu.Lock()
	if g.csrfExemptPaths == nil {
		g.csrfExemptPaths = make(map[string]bool, len(paths))
	}
	for _, p := range paths {
		if p != "" {
			g.csrfExemptPaths[p] = true
		}
	}
	g.csrfExemptMu.Unlock()
}

// csrfExempt reports whether r is outside CSRF checking.
//
// /api/ is exempt because token CSRF is meaningless for clients that
// authenticate with a bearer token rather than a cookie. Individual webhook
// receiver routes opt in via ExemptCSRF(path) so sibling routes (such as
// session-authenticated webhook management pages) keep full CSRF protection.
//
// The path is checked both decoded and as chi routes on it (the path as the
// request wrote it, when that differs), so that a path cannot be exempt as
// one and routed as another.
func (g *Tjo) csrfExempt(r *http.Request) bool {
	if raw := r.URL.RawPath; raw != "" && !g.csrfExemptPath(raw) {
		return false
	}
	return g.csrfExemptPath(r.URL.Path)
}

func (g *Tjo) csrfExemptPath(path string) bool {
	if hasDotSegment(path) {
		return false
	}
	if strings.HasPrefix(path, "/api/") {
		return true
	}
	g.csrfExemptMu.RLock()
	ok := g.csrfExemptPaths[path]
	g.csrfExemptMu.RUnlock()
	return ok
}

// hasDotSegment reports whether path has a "." or ".." segment. A router
// that cleans paths routes such a path somewhere other than its prefix says,
// so an exemption by prefix must not cover it. Only whole segments count, so
// a name such as "v1..v2" is left alone.
func hasDotSegment(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func (g *Tjo) csrfFailed(w http.ResponseWriter, r *http.Request) {
	if g.Logging != nil && g.Logging.Logger != nil {
		g.Logging.Logger.Warn("CSRF check failed", map[string]interface{}{
			"method": r.Method,
			"path":   r.URL.Path,
		})
	}

	if strings.Contains(r.Header.Get("Accept"), "application/json") ||
		r.Header.Get("X-Requested-With") == "XMLHttpRequest" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"CSRF token mismatch","code":"CSRF_ERROR"}`))
		return
	}

	http.Error(w, "CSRF token mismatch", http.StatusForbidden)
}
