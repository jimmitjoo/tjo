package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/jimmitjoo/tjo/authz"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/session"
)

const (
	// IdempotencyKeyHeader is the request header carrying the client's
	// idempotency key (Stripe / IETF draft-ietf-httpapi-idempotency-key-header).
	IdempotencyKeyHeader = "Idempotency-Key"

	// IdempotencyReplayedHeader is set to "true" on responses served from the
	// idempotency cache rather than a fresh handler execution.
	IdempotencyReplayedHeader = "Idempotency-Replayed"

	defaultIdempotencyTTL             = 24 * time.Hour
	defaultIdempotencyLockTTL         = 30 * time.Second
	minIdempotencyLockTTL             = time.Second
	minIdempotencyRenewAttempt        = 50 * time.Millisecond
	defaultIdempotencyConcurrentWait  = 5 * time.Second
	defaultIdempotencyMaxRequestBody  = 1 << 20 // 1 MiB
	defaultIdempotencyMaxResponseBody = 1 << 20 // 1 MiB
	maxIdempotencyKeyLen              = 255
	idempotencySaveTimeout            = 5 * time.Second
	idempotencyPollInterval           = 25 * time.Millisecond
)

var (
	// ErrIdempotencyStoreRequired is returned by NewIdempotency when store is nil.
	ErrIdempotencyStoreRequired = errors.New("api: idempotency middleware requires a cache.Cache")

	// ErrIdempotencyLockerRequired is returned by NewIdempotency when neither
	// store nor WithIdempotencyLocker provides a cache.Locker.
	ErrIdempotencyLockerRequired = errors.New("api: idempotency middleware requires a cache.Locker")
)

type idempotencyConfig struct {
	store           cache.Cache
	locker          cache.Locker
	ttl             time.Duration
	lockTTL         time.Duration
	concurrentWait  time.Duration
	methods         map[string]bool
	callerID        func(*http.Request) string
	requireKey      bool
	maxRequestBody  int64
	maxResponseBody int
}

// IdempotencyOption configures the Idempotency middleware.
type IdempotencyOption func(*idempotencyConfig)

// WithIdempotencyTTL sets how long stored responses are kept for replay.
// Defaults to 24 hours.
func WithIdempotencyTTL(d time.Duration) IdempotencyOption {
	return func(c *idempotencyConfig) {
		if d > 0 {
			c.ttl = d
		}
	}
}

// WithIdempotencyLockTTL sets the TTL of the in-flight distributed lock.
// Running handlers renew the lock automatically before expiry. Defaults to 30s.
// A positive value under 1s is raised to 1s: the lock is renewed every third
// of its TTL, and a TTL of a few nanoseconds made that interval 0, so the lock
// was never renewed and expired at once (#247).
func WithIdempotencyLockTTL(d time.Duration) IdempotencyOption {
	return func(c *idempotencyConfig) {
		if d > 0 {
			c.lockTTL = max(d, minIdempotencyLockTTL)
		}
	}
}

// WithIdempotencyConcurrentWait sets how long a concurrent duplicate request
// waits for the first request to finish before returning 409 Conflict. Set to 0
// to return 409 Conflict immediately. Defaults to 5 seconds.
func WithIdempotencyConcurrentWait(d time.Duration) IdempotencyOption {
	return func(c *idempotencyConfig) {
		if d >= 0 {
			c.concurrentWait = d
		}
	}
}

// WithIdempotencyMethods sets which HTTP methods the middleware intercepts.
// Defaults to POST.
func WithIdempotencyMethods(methods ...string) IdempotencyOption {
	return func(c *idempotencyConfig) {
		m := make(map[string]bool, len(methods))
		for _, method := range methods {
			method = strings.ToUpper(strings.TrimSpace(method))
			if method != "" {
				m[method] = true
			}
		}
		if len(m) > 0 {
			c.methods = m
		}
	}
}

// WithIdempotencyCaller sets a function that extracts a stable caller identity
// (such as an authenticated user ID from the session or an API client ID) used
// to scope idempotency keys so distinct callers never collide or read each
// other's responses.
//
// When unset, the middleware reads the authenticated actor from authz.ActorFrom
// (using OrganizationID and ID). For standard session-based tjo apps, pass
// WithIdempotencySession(app.HTTP.Session) (or WithIdempotencyCaller(SessionCaller(app.HTTP.Session))).
// If the caller identity is empty, the request fails closed with 400 Bad Request
// rather than sharing an anonymous scope. Mount this middleware AFTER
// authentication middleware.
func WithIdempotencyCaller(fn func(*http.Request) string) IdempotencyOption {
	return func(c *idempotencyConfig) {
		c.callerID = fn
	}
}

// WithIdempotencySession configures the middleware to scope idempotency keys by
// the authenticated actor (authz.ActorFrom) or the signed-in session's "userID"
// in sess (app.HTTP.Session).
func WithIdempotencySession(sess *scs.SessionManager) IdempotencyOption {
	return WithIdempotencyCaller(SessionCaller(sess))
}

// SessionCaller returns a caller-identity function for WithIdempotencyCaller
// that checks authz.ActorFrom(ctx) first and falls back to the signed-in user's
// session.KeyUserID ("userID") in sess (app.HTTP.Session). Unauthenticated
// requests return "" so the middleware fails closed with 400 Bad Request.
func SessionCaller(sess *scs.SessionManager) func(*http.Request) string {
	return func(r *http.Request) string {
		if actor := defaultIdempotencyCaller(r); actor != "" {
			return actor
		}
		if sess == nil {
			return ""
		}
		val, ok := sessionUserID(r.Context(), sess)
		if !ok {
			return ""
		}
		switch v := val.(type) {
		case nil:
			return ""
		case string:
			v = strings.TrimSpace(v)
			if v == "" {
				return ""
			}
			return "session:" + v
		case int:
			if v == 0 {
				return ""
			}
			return fmt.Sprintf("session:%d", v)
		case int64:
			if v == 0 {
				return ""
			}
			return fmt.Sprintf("session:%d", v)
		case uint:
			if v == 0 {
				return ""
			}
			return fmt.Sprintf("session:%d", v)
		case uint64:
			if v == 0 {
				return ""
			}
			return fmt.Sprintf("session:%d", v)
		default:
			s := strings.TrimSpace(fmt.Sprint(v))
			if s == "" || s == "0" {
				return ""
			}
			return "session:" + s
		}
	}
}

func sessionUserID(ctx context.Context, sess *scs.SessionManager) (val any, ok bool) {
	defer func() {
		// scs panics if SessionLoad middleware was not mounted on this route.
		// Fail closed with an empty caller rather than crashing the request.
		if rec := recover(); rec != nil {
			slog.Warn("api: SessionCaller called without session middleware in context", "panic", rec)
			val, ok = nil, false
		}
	}()
	if !sess.Exists(ctx, session.KeyUserID) {
		return nil, false
	}
	return sess.Get(ctx, session.KeyUserID), true
}

// WithIdempotencyLocker sets an explicit cache.Locker when store itself does
// not implement cache.Locker.
func WithIdempotencyLocker(l cache.Locker) IdempotencyOption {
	return func(c *idempotencyConfig) {
		c.locker = l
	}
}

// WithIdempotencyRequireKey rejects requests on covered methods that omit the
// Idempotency-Key header with 400 Bad Request.
func WithIdempotencyRequireKey() IdempotencyOption {
	return func(c *idempotencyConfig) {
		c.requireKey = true
	}
}

// WithIdempotencyMaxRequestBody caps the request body buffered for
// fingerprinting. Larger bodies are rejected with 413 Request Entity Too Large.
// Defaults to 1 MiB.
func WithIdempotencyMaxRequestBody(n int64) IdempotencyOption {
	return func(c *idempotencyConfig) {
		if n > 0 {
			c.maxRequestBody = n
		}
	}
}

// WithIdempotencyMaxResponseBody caps the response body buffered for caching.
// Larger responses are still written in full to the caller but are not cached.
// Defaults to 1 MiB.
func WithIdempotencyMaxResponseBody(n int) IdempotencyOption {
	return func(c *idempotencyConfig) {
		if n > 0 {
			c.maxResponseBody = n
		}
	}
}

type idempotencyRecord struct {
	Fingerprint   string      `json:"fingerprint"`
	Status        int         `json:"status,omitempty"`
	Headers       http.Header `json:"headers,omitempty"`
	Body          []byte      `json:"body,omitempty"`
	NotReplayable bool        `json:"not_replayable,omitempty"`
}

// NewIdempotency builds an Idempotency-Key middleware backed by store and its
// cache.Locker. Returns an error if store is nil or no cache.Locker is
// available, so misconfiguration fails closed at boot.
func NewIdempotency(store cache.Cache, opts ...IdempotencyOption) (func(http.Handler) http.Handler, error) {
	cfg := &idempotencyConfig{
		store:           store,
		ttl:             defaultIdempotencyTTL,
		lockTTL:         defaultIdempotencyLockTTL,
		concurrentWait:  defaultIdempotencyConcurrentWait,
		methods:         map[string]bool{http.MethodPost: true},
		callerID:        defaultIdempotencyCaller,
		maxRequestBody:  defaultIdempotencyMaxRequestBody,
		maxResponseBody: defaultIdempotencyMaxResponseBody,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	if cfg.store == nil {
		return nil, ErrIdempotencyStoreRequired
	}
	if cfg.locker == nil {
		if l, ok := cfg.store.(cache.Locker); ok {
			cfg.locker = l
		}
	}
	if cfg.locker == nil {
		return nil, ErrIdempotencyLockerRequired
	}
	if cfg.callerID == nil {
		cfg.callerID = defaultIdempotencyCaller
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cfg.serveHTTP(w, r, next)
		})
	}, nil
}

// Idempotency returns a chi/net/http middleware enforcing Idempotency-Key on
// POST (or configured) requests. If store is nil or does not provide a
// cache.Locker, the middleware fails closed with 503 Service Unavailable
// instead of silently allowing duplicate executions.
func Idempotency(store cache.Cache, opts ...IdempotencyOption) func(http.Handler) http.Handler {
	mw, err := NewIdempotency(store, opts...)
	if err == nil {
		return mw
	}
	slog.Error("api: idempotency middleware misconfigured; failing closed", "error", err)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Still inspect whether the request would be covered by idempotency.
			if r.Header.Get(IdempotencyKeyHeader) != "" || r.Method == http.MethodPost {
				ErrorFor(w, r, http.StatusServiceUnavailable, "IDEMPOTENCY_UNAVAILABLE", "Idempotency store is not configured", nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func defaultIdempotencyCaller(r *http.Request) string {
	actor, ok := authz.ActorFrom(r.Context())
	if !ok || !actor.IsAuthenticated() {
		return ""
	}
	if actor.OrganizationID != "" {
		return "actor:" + actor.OrganizationID + ":" + actor.ID
	}
	return "actor:" + actor.ID
}

// isCacheableIdempotencyStatus reports whether a response status should be
// stored for replay. Following Stripe's model, only 2xx successes and
// deterministic client errors (400, 404, 422) are cached; transient failures
// (401, 403, 408, 409, 429 and all 5xx) are not cached so clients can retry
// with the same Idempotency-Key once auth, rate limits or outages clear.
func isCacheableIdempotencyStatus(status int) bool {
	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		return true
	}
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func validateIdempotencyKey(values []string) (string, bool, error) {
	if len(values) == 0 {
		return "", false, nil
	}
	if len(values) > 1 {
		return "", true, errors.New("multiple Idempotency-Key headers are not allowed")
	}
	key := strings.TrimSpace(values[0])
	if key == "" {
		return "", true, errors.New("Idempotency-Key header cannot be empty")
	}
	if len(key) > maxIdempotencyKeyLen {
		return "", true, fmt.Errorf("Idempotency-Key header exceeds %d bytes", maxIdempotencyKeyLen)
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] == 0x7f {
			return "", true, errors.New("Idempotency-Key header contains invalid control characters")
		}
	}
	return key, true, nil
}

func idempotencyCacheKeys(caller, key string) (resKey, lockKey string) {
	// Length-prefix both components before hashing so distinct (caller, key)
	// pairs can never collide and raw keys/tokens never appear in store keys.
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s:%d:%s", len(caller), caller, len(key), key)
	digest := hex.EncodeToString(h.Sum(nil))
	return "idemp:res:" + digest, "idemp:lock:" + digest
}

func requestFingerprint(r *http.Request, body []byte) string {
	h := sha256.New()
	h.Write([]byte(r.Method))
	h.Write([]byte{0})
	h.Write([]byte(r.URL.Path))
	h.Write([]byte{0})
	h.Write([]byte(r.URL.RawQuery))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

func (c *idempotencyConfig) serveHTTP(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if !c.methods[r.Method] {
		next.ServeHTTP(w, r)
		return
	}

	key, present, err := validateIdempotencyKey(r.Header.Values(IdempotencyKeyHeader))
	if err != nil {
		ErrorFor(w, r, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", err.Error(), nil)
		return
	}
	if !present {
		if c.requireKey {
			ErrorFor(w, r, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", "Idempotency-Key header is required", nil)
			return
		}
		next.ServeHTTP(w, r)
		return
	}

	// Read and bound the request body so we can fingerprint it and restore
	// r.Body for downstream handlers.
	var bodyBytes []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, c.maxRequestBody+1)
		raw, readErr := io.ReadAll(limited)
		_ = r.Body.Close()
		if readErr != nil {
			ErrorFor(w, r, http.StatusBadRequest, "INVALID_REQUEST_BODY", "Could not read request body", nil)
			return
		}
		if int64(len(raw)) > c.maxRequestBody {
			ErrorFor(w, r, http.StatusRequestEntityTooLarge, "REQUEST_BODY_TOO_LARGE", "Request body exceeds idempotency limit", nil)
			return
		}
		bodyBytes = raw
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	caller := strings.TrimSpace(c.callerID(r))
	if caller == "" {
		slog.Warn("api: idempotency middleware rejected request without caller identity; mount after auth or set WithIdempotencyCaller",
			"path", r.URL.Path)
		ErrorFor(w, r, http.StatusBadRequest, "IDEMPOTENCY_CALLER_REQUIRED",
			"Idempotency-Key requires an authenticated caller", nil)
		return
	}

	resKey, lockKey := idempotencyCacheKeys(caller, key)
	fp := requestFingerprint(r, bodyBytes)

	// Fast path: check for an already completed response.
	if rec, ok, err := c.loadRecord(r.Context(), resKey); err != nil {
		slog.Error("api: idempotency store read failed", "error", err)
		ErrorFor(w, r, http.StatusServiceUnavailable, "IDEMPOTENCY_UNAVAILABLE", "Idempotency store is temporarily unavailable", nil)
		return
	} else if ok {
		replayOrConflict(w, r, rec, fp)
		return
	}

	// Acquire the distributed lock for this (caller, key) pair, waiting up to
	// concurrentWait if another request is currently executing.
	lk, takenAt, rec, handled := c.acquireOrWait(w, r, resKey, lockKey)
	if handled {
		return
	}
	if rec != nil {
		replayOrConflict(w, r, rec, fp)
		return
	}

	// Double-check after acquiring the lock in case the prior holder finished
	// and released the lock right between our initial Get and Lock.
	if existing, ok, err := c.loadRecord(r.Context(), resKey); err != nil {
		c.releaseLock(lk)
		slog.Error("api: idempotency store read failed after lock", "error", err)
		ErrorFor(w, r, http.StatusServiceUnavailable, "IDEMPOTENCY_UNAVAILABLE", "Idempotency store is temporarily unavailable", nil)
		return
	} else if ok {
		c.releaseLock(lk)
		replayOrConflict(w, r, existing, fp)
		return
	}

	// Run the handler while keeping the distributed lock extended. If the
	// renewer gives up, because the lock was lost or the store could not renew
	// it in time, the handler's context is cancelled.
	handlerCtx, cancelHandler := context.WithCancelCause(r.Context())
	defer cancelHandler(nil)

	var renewalFailed atomic.Bool
	stopExtender := startIdempotencyLockExtender(c.locker, lockKey, lk, takenAt, c.lockTTL, func(cause error) {
		renewalFailed.Store(true)
		cancelHandler(cause)
	})

	buf := newResponseBuffer(w, c.maxResponseBody)
	completed := false
	defer func() {
		if completed {
			return
		}
		cur := stopExtender()
		// A handler that panicked is released so the client can retry, unless
		// the renewer gave up first: then the lock is kept for a full TTL, for
		// the reasons finishAfterGiveUp gives.
		if renewalFailed.Load() {
			c.reclaimLock(cur, lockKey)
		} else {
			c.releaseLock(cur)
		}
	}()

	next.ServeHTTP(buf, r.WithContext(handlerCtx))
	completed = true
	lk = stopExtender()

	status := buf.status
	if status == 0 {
		status = http.StatusOK
	}

	// A handler whose context was cancelled (the renewer gave up, or the
	// client went away) may have stopped before doing anything, so only an
	// explicit 2xx it wrote itself is stored as the key's result. An empty
	// 200 from a handler that returned on ctx.Err() was replayed for 24h as
	// if the work had been done (#247).
	storable := isCacheableIdempotencyStatus(status)
	if handlerCtx.Err() != nil {
		storable = buf.wroteHdr && status >= http.StatusOK && status < http.StatusMultipleChoices
	}
	record := func() *idempotencyRecord {
		if buf.overflow {
			slog.Warn("api: idempotency response exceeded MaxResponseBody; storing non-replayable marker",
				"path", r.URL.Path, "limit", c.maxResponseBody)
			return &idempotencyRecord{Fingerprint: fp, NotReplayable: true}
		}
		return &idempotencyRecord{
			Fingerprint: fp,
			Status:      status,
			Headers:     cloneCacheableHeaders(buf.headers),
			Body:        buf.body.Bytes(),
		}
	}

	if renewalFailed.Load() {
		c.finishAfterGiveUp(lk, lockKey, resKey, storable, record, r.URL.Path, status)
	} else {
		// Persist deterministic responses BEFORE releasing the lock so any
		// waiting duplicate sees the stored record immediately upon wake-up.
		// Use a detached context so a client disconnect after the side effect
		// does not drop it.
		//
		// If the response exceeded MaxResponseBody, store a small
		// NotReplayable sentinel so retries get 409 instead of running the
		// side effect again. If storing fails after a cacheable side effect,
		// keep the lock held until lockTTL expires rather than releasing it
		// immediately.
		//
		// A handler whose client went away and that wrote nothing has not
		// said whether it did its work: it may have ignored the cancellation
		// and committed. Its lock is kept for a full TTL, as after a give-up,
		// so a quick retry gets 409; releasing it let the retry run the side
		// effect again (#247). One that wrote an error has said it did not
		// finish, and is released as after a 5xx.
		keepLock := false
		if storable {
			if err := c.saveRecord(resKey, record()); err != nil {
				slog.Error("api: could not store idempotency response; retaining lock until TTL", "error", err)
				keepLock = true
			}
		} else if handlerCtx.Err() != nil && !buf.wroteHdr {
			slog.Warn("api: cancelled idempotent handler returned without a response; retaining lock until TTL",
				"path", r.URL.Path)
			c.reclaimLock(lk, lockKey)
			keepLock = true
		}
		if !keepLock {
			c.releaseLock(lk)
		}
	}

	if !buf.overflow {
		buf.flushTo(w)
	}
}

// finishAfterGiveUp settles a key whose lock renewer gave up while the
// handler ran. The handler's context was cancelled, but it may still have
// committed its side effect, whatever it returned. Releasing the lock then
// let a retry take it, find nothing stored and run the handler again,
// charging a payment twice (#247).
//
// So the request first holds the lock again: it renews its own, or takes the
// key anew if the lock has expired or was lost. Only while it holds the lock
// does it check for a stored response and store its own, so no other request
// runs or stores in between and the response that is kept is the one its
// client was shown. If another request holds the key, that one decides what
// is stored, and nothing is written here.
//
// The lock is released only once a response is stored under the key.
// Otherwise it is kept, renewed for a full TTL, so a retry gets 409 until it
// expires rather than a second execution.
func (c *idempotencyConfig) finishAfterGiveUp(lk *cache.Lock, lockKey, resKey string, storable bool, record func() *idempotencyRecord, path string, status int) {
	held, ok := c.reclaimLock(lk, lockKey)
	if !ok {
		slog.Warn("api: idempotency lock renewal failed and the lock could not be held again (another request holds it, or the store did not answer); not storing the response",
			"path", path, "status", status)
		return
	}
	if !storable {
		slog.Warn("api: idempotency lock renewal failed while the handler ran; retaining lock until TTL",
			"path", path, "status", status)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), idempotencySaveTimeout)
	_, exists, err := c.loadRecord(ctx, resKey)
	cancel()
	switch {
	case err == nil && exists:
		// Another request took the lost lock, finished and stored first.
	case err != nil:
		// The lock is held, so nobody else can store meanwhile: a failed read
		// is no reason to drop a response the store may still take.
		slog.Warn("api: could not check for a stored idempotency response; storing anyway", "error", err)
		fallthrough
	default:
		if err := c.saveRecord(resKey, record()); err != nil {
			slog.Error("api: could not store idempotency response after lock renewal failed; retaining lock until TTL",
				"error", err)
			return
		}
	}
	c.releaseLock(held)
}

// reclaimLock makes sure the request holds the key's lock for a full TTL
// from now: it renews lk, or takes the key anew if lk has expired or was lost.
// It reports false if the lock could not be had, because another request
// holds it or the store did not answer.
//
// A Lock whose answer is lost leaves no lock behind (#616), so after one that
// failed without saying another request holds the key, it tries once more.
// Giving up there left the key neither locked nor stored, and a retry ran the
// handler a second time.
func (c *idempotencyConfig) reclaimLock(lk *cache.Lock, lockKey string) (*cache.Lock, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), idempotencySaveTimeout)
	defer cancel()
	if err := lk.Extend(ctx, c.lockTTL); err == nil {
		return lk, true
	}
	fresh, err := c.locker.Lock(ctx, lockKey, c.lockTTL)
	if err != nil && !errors.Is(err, cache.ErrLockNotAcquired) && ctx.Err() == nil {
		fresh, err = c.locker.Lock(ctx, lockKey, c.lockTTL)
	}
	if err != nil {
		return nil, false
	}
	return fresh, true
}

// acquireOrWait also returns when the lock was asked for: its TTL runs from
// then (the store stamps expiry at that moment or later), so renewal is timed
// from it and not from whenever the handler happens to start.
func (c *idempotencyConfig) acquireOrWait(w http.ResponseWriter, r *http.Request, resKey, lockKey string) (*cache.Lock, time.Time, *idempotencyRecord, bool) {
	ctx := r.Context()
	takenAt := time.Now()
	lk, err := c.locker.Lock(ctx, lockKey, c.lockTTL)
	if err == nil {
		return lk, takenAt, nil, false
	}
	if !errors.Is(err, cache.ErrLockNotAcquired) {
		slog.Error("api: idempotency lock failed", "error", err)
		ErrorFor(w, r, http.StatusServiceUnavailable, "IDEMPOTENCY_UNAVAILABLE", "Idempotency lock is temporarily unavailable", nil)
		return nil, time.Time{}, nil, true
	}

	if c.concurrentWait <= 0 {
		w.Header().Set("Retry-After", "1")
		ErrorFor(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_IN_PROGRESS", "A request with this Idempotency-Key is already in progress", nil)
		return nil, time.Time{}, nil, true
	}

	deadline := time.NewTimer(c.concurrentWait)
	defer deadline.Stop()
	ticker := time.NewTicker(idempotencyPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, time.Time{}, nil, true
		case <-deadline.C:
			w.Header().Set("Retry-After", "1")
			ErrorFor(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_IN_PROGRESS", "A request with this Idempotency-Key is already in progress", nil)
			return nil, time.Time{}, nil, true
		case <-ticker.C:
			if rec, ok, err := c.loadRecord(ctx, resKey); err != nil {
				slog.Error("api: idempotency store read failed while waiting", "error", err)
				ErrorFor(w, r, http.StatusServiceUnavailable, "IDEMPOTENCY_UNAVAILABLE", "Idempotency store is temporarily unavailable", nil)
				return nil, time.Time{}, nil, true
			} else if ok {
				return nil, time.Time{}, rec, false
			}

			// The first holder may have failed with 5xx or panicked and released
			// the lock without caching a response; try taking ownership now.
			takenAt := time.Now()
			lk, err := c.locker.Lock(ctx, lockKey, c.lockTTL)
			if err == nil {
				return lk, takenAt, nil, false
			}
			if !errors.Is(err, cache.ErrLockNotAcquired) {
				slog.Error("api: idempotency lock retry failed", "error", err)
				ErrorFor(w, r, http.StatusServiceUnavailable, "IDEMPOTENCY_UNAVAILABLE", "Idempotency lock is temporarily unavailable", nil)
				return nil, time.Time{}, nil, true
			}
		}
	}
}

func (c *idempotencyConfig) loadRecord(ctx context.Context, resKey string) (*idempotencyRecord, bool, error) {
	val, err := c.store.Get(ctx, resKey)
	if errors.Is(err, cache.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var raw []byte
	switch v := val.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return nil, false, fmt.Errorf("api: unexpected idempotency cache value type %T", val)
	}
	var rec idempotencyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

func (c *idempotencyConfig) saveRecord(resKey string, rec *idempotencyRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ttlSec := int(c.ttl / time.Second)
	if ttlSec < 1 {
		ttlSec = 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), idempotencySaveTimeout)
	defer cancel()
	return c.store.Set(ctx, resKey, string(raw), ttlSec)
}

func (c *idempotencyConfig) releaseLock(lk *cache.Lock) {
	if lk == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), idempotencySaveTimeout)
	defer cancel()
	if err := lk.Release(ctx); err != nil && !errors.Is(err, cache.ErrLockNotHeld) {
		slog.Warn("api: could not release idempotency lock", "error", err)
	}
}

func replayOrConflict(w http.ResponseWriter, r *http.Request, rec *idempotencyRecord, fp string) {
	if subtle.ConstantTimeCompare([]byte(rec.Fingerprint), []byte(fp)) != 1 {
		ErrorFor(w, r, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_MISMATCH",
			"Idempotency-Key was already used with a different request payload or endpoint", nil)
		return
	}
	if rec.NotReplayable {
		ErrorFor(w, r, http.StatusConflict, "IDEMPOTENCY_RESPONSE_NOT_REPLAYABLE",
			"Original request already completed, but its response exceeded the cache limit and cannot be replayed", nil)
		return
	}
	dst := w.Header()
	for k, vals := range rec.Headers {
		dst[k] = append([]string(nil), vals...)
	}
	dst.Set(IdempotencyReplayedHeader, "true")
	status := rec.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if len(rec.Body) > 0 {
		_, _ = w.Write(rec.Body)
	}
}

var uncacheableHeaders = map[string]bool{
	"Connection":              true,
	"Keep-Alive":              true,
	"Proxy-Authenticate":      true,
	"Proxy-Authorization":     true,
	"Te":                      true,
	"Trailer":                 true,
	"Transfer-Encoding":       true,
	"Upgrade":                 true,
	"Date":                    true,
	"Content-Length":          true,
	"Set-Cookie":              true,
	IdempotencyReplayedHeader: true,
}

func cloneCacheableHeaders(src http.Header) http.Header {
	out := make(http.Header, len(src))
	for k, vals := range src {
		canon := http.CanonicalHeaderKey(k)
		if uncacheableHeaders[canon] {
			continue
		}
		out[canon] = append([]string(nil), vals...)
	}
	return out
}

type responseBuffer struct {
	w        http.ResponseWriter
	headers  http.Header
	status   int
	wroteHdr bool
	body     bytes.Buffer
	maxBytes int
	overflow bool
}

func newResponseBuffer(w http.ResponseWriter, maxBytes int) *responseBuffer {
	return &responseBuffer{
		w:        w,
		headers:  make(http.Header),
		maxBytes: maxBytes,
	}
}

func (b *responseBuffer) Header() http.Header {
	if b.overflow {
		return b.w.Header()
	}
	return b.headers
}

func (b *responseBuffer) WriteHeader(code int) {
	if b.wroteHdr {
		return
	}
	b.wroteHdr = true
	b.status = code
	if b.overflow {
		b.w.WriteHeader(code)
	}
}

func (b *responseBuffer) Write(p []byte) (int, error) {
	if !b.wroteHdr {
		b.WriteHeader(http.StatusOK)
	}
	if b.overflow {
		return b.w.Write(p)
	}
	if b.body.Len()+len(p) > b.maxBytes {
		b.overflow = true
		b.copyHeadersTo(b.w)
		b.w.WriteHeader(b.status)
		if b.body.Len() > 0 {
			if _, err := b.w.Write(b.body.Bytes()); err != nil {
				return 0, err
			}
			b.body.Reset()
		}
		return b.w.Write(p)
	}
	return b.body.Write(p)
}

func (b *responseBuffer) copyHeadersTo(dst http.ResponseWriter) {
	out := dst.Header()
	for k, vals := range b.headers {
		out[k] = append([]string(nil), vals...)
	}
}

func (b *responseBuffer) flushTo(dst http.ResponseWriter) {
	b.copyHeadersTo(dst)
	status := b.status
	if status == 0 {
		status = http.StatusOK
	}
	dst.WriteHeader(status)
	if b.body.Len() > 0 {
		_, _ = dst.Write(b.body.Bytes())
	}
}

// renewAttemptTimeout bounds one renewal attempt, given the time left before
// the renewer gives up. Each attempt gets at most half of it, so one that
// hangs leaves room for another: given all of it, a single hung call used up
// the budget and the handler was cancelled (#247). Halving never goes below
// minIdempotencyRenewAttempt, unless less than that is left.
func renewAttemptTimeout(remaining time.Duration) time.Duration {
	d := remaining / 2
	if d < minIdempotencyRenewAttempt {
		d = minIdempotencyRenewAttempt
		if remaining < d {
			d = remaining
		}
	}
	if d > idempotencySaveTimeout {
		d = idempotencySaveTimeout
	}
	return d
}

// startIdempotencyLockExtender renews lk every third of ttl until the
// returned stop function is called. If a renewal has not succeeded by a
// margin before the lock would expire, or the lock is found to be gone, it
// calls onLost once.
//
// It keeps renewing after that until stopped, as well as it can: a handler
// may ignore its cancelled context and run on, and while it does, the lock
// must still keep a retry out. (A handler that never returns therefore holds
// the key for as long as it runs, and retries keep getting 409.) The renewer
// used to stop for good when it gave up, so the lock expired at most a margin
// later while the handler still ran (#247).
//
// If Extend reports cache.ErrLockNotHeld (the lock expired during a longer
// outage or was evicted from Redis), the renewer calls locker.Lock to take
// the key back if it is free, narrowing the window in which a retry can run
// alongside an uncancellable handler (#284). The window between loss and
// retake is narrowed, not eliminated. If another request already holds the
// key (cache.ErrLockNotAcquired), the renewer stops without stealing it,
// unless an earlier re-acquire Lock returned an ambiguous error (for example
// a timeout after SET NX applied) within the last ttl, in which case it keeps
// retrying until that potential orphan expires.
//
// The returned stop function waits for the renewer goroutine to exit and
// returns the latest *cache.Lock (the original lk, or the most recently
// re-acquired lock) so finishAfterGiveUp and panic cleanup operate on the
// active token with no data race.
func startIdempotencyLockExtender(
	locker cache.Locker,
	lockKey string,
	lk *cache.Lock,
	takenAt time.Time,
	ttl time.Duration,
	onLost func(error),
) func() *cache.Lock {
	every := ttl / 3
	if every <= 0 {
		return func() *cache.Lock { return lk }
	}
	margin := ttl / 6
	if margin > 5*time.Second {
		margin = 5 * time.Second
	}
	retryDelay := every / 4
	if retryDelay < 10*time.Millisecond {
		retryDelay = 10 * time.Millisecond
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cur := lk
	go func() {
		defer close(done)

		confirmed := takenAt
		wait := max(time.Until(confirmed.Add(every)), 0)
		gaveUp := false
		lockLost := false
		var ambiguousUntil time.Time
		giveUp := func(cause error) {
			gaveUp = true
			onLost(cause)
		}

		for {
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			} else if ctx.Err() != nil {
				return
			}

			giveUpAt := confirmed.Add(ttl - margin)
			// After giving up there is no deadline left to keep: each attempt
			// gets half the renewal interval, as when the lock is fresh.
			opTimeout := renewAttemptTimeout(every)
			if !gaveUp {
				remaining := time.Until(giveUpAt)
				if remaining <= 0 {
					giveUp(fmt.Errorf("%w: could not extend idempotency lock: %v", cache.ErrLockNotHeld, context.DeadlineExceeded))
					wait = 0
					continue
				}
				opTimeout = renewAttemptTimeout(remaining)
			}

			attemptStart := time.Now()
			if lockLost {
				if locker == nil || ctx.Err() != nil {
					return
				}
				// Detach cancellation while Lock is in flight: stopExtender()
				// cancelling Lock right after the store accepted SET NX / INSERT
				// would hide the new token, leaving an orphan lock that blocks
				// our own finishAfterGiveUp from reclaiming the key (#284).
				reacqCtx, reacqCancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
				fresh, err := locker.Lock(reacqCtx, lockKey, ttl)
				reacqCancel()

				if err == nil {
					// Record fresh even if ctx was cancelled concurrently so
					// stopExtender hands it to serveHTTP instead of orphaning it.
					cur = fresh
					if ctx.Err() != nil {
						return
					}
					lockLost = false
					ambiguousUntil = time.Time{}
					confirmed = attemptStart
					wait = max(time.Until(confirmed.Add(every)), 0)
					continue
				}
				if ctx.Err() != nil {
					return
				}
				if errors.Is(err, cache.ErrLockNotAcquired) {
					if !ambiguousUntil.IsZero() && time.Now().Before(ambiguousUntil) {
						wait = retryDelay
						continue
					}
					return
				}
				// Ambiguous failure (timeout, network error, store outage): the
				// store may have written our lock before the reply was lost, so
				// treat ErrLockNotAcquired as maybe-ours for one full ttl.
				ambiguousUntil = time.Now().Add(ttl)
				wait = retryDelay
				continue
			}

			extCtx, extCancel := context.WithTimeout(ctx, opTimeout)
			err := cur.Extend(extCtx, ttl)
			extCancel()

			if ctx.Err() != nil {
				return
			}

			switch {
			case err == nil:
				confirmed = attemptStart
				wait = max(time.Until(confirmed.Add(every)), 0)

			case errors.Is(err, cache.ErrLockNotHeld):
				if !gaveUp {
					giveUp(cache.ErrLockNotHeld)
				}
				lockLost = true
				wait = 0

			case gaveUp:
				wait = retryDelay

			case !time.Now().Before(giveUpAt):
				giveUp(fmt.Errorf("%w: could not extend idempotency lock: %v", cache.ErrLockNotHeld, err))
				wait = 0

			default:
				wait = max(time.Until(giveUpAt), 0)
				if wait > retryDelay {
					wait = retryDelay
				}
			}
		}
	}()

	return func() *cache.Lock {
		cancel()
		<-done
		return cur
	}
}
