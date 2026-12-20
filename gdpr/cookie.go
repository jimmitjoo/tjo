package gdpr

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// CookieName is the cookie that holds a visitor's answer to the banner.
const CookieName = "tjo_consent"

// CookieConfig configures CookieConsent.
type CookieConfig struct {
	// Purposes are the optional purposes the banner asks about, such as
	// "analytics" and "marketing", named as a Source is. Cookies that are
	// strictly necessary need no consent and have no purpose here. With
	// none there is nothing to ask: every visitor counts as asked, nothing
	// is allowed, and the banner is not shown.
	Purposes []string

	// Version is the version of the terms the banner shows. Raise it when
	// they change: an answer to an older version counts as none, so every
	// visitor is asked again.
	Version int

	// Secret signs the cookie, at least 16 bytes: the application's KEY
	// will do, since a key of its own is derived from it.
	Secret []byte

	// MaxAge is how long an answer counts; 180 days when zero.
	MaxAge time.Duration

	// Insecure leaves Secure off the cookie, for development over plain
	// HTTP; follow the session cookie's COOKIE_SECURE.
	Insecure bool

	// Consents, with Subject, keeps a signed-in visitor's answer as proof
	// (GDPR article 7(1)). Subject returns the visitor's ID, or "" for one
	// who is not signed in, whose answer is only the cookie.
	Consents *Consents
	Subject  func(*http.Request) string

	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// CookieConsent is the cookie banner's server side: Middleware reads the
// visitor's answer into the request's context, where Allowed and Asked
// read it, and Handler takes the banner's form.
type CookieConsent struct {
	cfg CookieConfig
	key []byte
}

// NewCookieConsent returns a CookieConsent, or an error for a config it
// cannot sign or ask with.
func NewCookieConsent(cfg CookieConfig) (*CookieConsent, error) {
	switch {
	case len(cfg.Secret) < 16:
		return nil, errors.New("gdpr: the cookie consent secret (the application's KEY) needs at least 16 bytes")
	case cfg.Version < 1:
		return nil, fmt.Errorf("gdpr: cookie consent version %d, want 1 or more", cfg.Version)
	case (cfg.Consents == nil) != (cfg.Subject == nil):
		return nil, errors.New("gdpr: the cookie consent needs Consents and Subject together")
	}
	for i, p := range cfg.Purposes {
		if !validName.MatchString(p) {
			return nil, fmt.Errorf("gdpr: purpose %q is not a name (a-z, 0-9, _ and -, at most 64)", p)
		}
		if slices.Contains(cfg.Purposes[:i], p) {
			return nil, fmt.Errorf("gdpr: purpose %q is listed twice", p)
		}
	}
	cfg.Purposes = slices.Clone(cfg.Purposes)
	if cfg.MaxAge <= 0 {
		cfg.MaxAge = 180 * 24 * time.Hour
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	mac := hmac.New(sha256.New, cfg.Secret)
	mac.Write([]byte("tjo gdpr consent cookie"))
	return &CookieConsent{cfg: cfg, key: mac.Sum(nil)}, nil
}

type answerKey struct{}

// answer is a visitor's answer: the purposes they allowed.
type answer struct{ allowed []string }

// Middleware puts the visitor's answer, if it is valid, in the request's
// context. With no purpose to ask about, the answer is that nothing is
// allowed.
func (c *CookieConsent) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(c.cfg.Purposes) == 0 {
			r = r.WithContext(context.WithValue(r.Context(), answerKey{}, answer{}))
		} else if a, ok := c.read(r); ok {
			r = r.WithContext(context.WithValue(r.Context(), answerKey{}, a))
		}
		next.ServeHTTP(w, r)
	})
}

// Asked reports whether the visitor has answered the banner: false shows it.
func Asked(ctx context.Context) bool {
	_, ok := ctx.Value(answerKey{}).(answer)
	return ok
}

// Allowed reports whether the visitor allowed purpose. Before they answer,
// and outside the middleware, nothing is.
func Allowed(ctx context.Context, purpose string) bool {
	a, _ := ctx.Value(answerKey{}).(answer)
	return slices.Contains(a.allowed, purpose)
}

// RequestFuncs are the banner's template functions, for
// render.RequestFuncs: consentAsked, consentPurposes, and consentReturnTo,
// the page being rendered, for the form's return_to.
func (c *CookieConsent) RequestFuncs() map[string]func(*http.Request) any {
	return map[string]func(*http.Request) any{
		"consentAsked":    func(r *http.Request) any { return func() bool { return Asked(r.Context()) } },
		"consentPurposes": func(*http.Request) any { return func() []string { return slices.Clone(c.cfg.Purposes) } },
		"consentReturnTo": func(r *http.Request) any { return func() string { return r.URL.RequestURI() } },
	}
}

// Handler takes the banner's form, a POST of choice ("all", "none" or
// "custom", with a purpose field per purpose allowed) and return_to, the
// page to go back to. Mount it behind the application's CSRF protection.
func (c *CookieConsent) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		var allowed []string
		switch r.PostFormValue("choice") {
		case "all":
			allowed = c.cfg.Purposes
		case "none":
		case "custom":
			for _, p := range c.cfg.Purposes {
				if slices.Contains(r.PostForm["purpose"], p) {
					allowed = append(allowed, p)
				}
			}
		default:
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		if err := c.record(r, allowed); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name: CookieName, Value: c.sign(allowed), Path: "/",
			MaxAge: int(c.cfg.MaxAge / time.Second), HttpOnly: true, Secure: !c.cfg.Insecure, SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, localPath(r.PostFormValue("return_to")), http.StatusSeeOther)
	})
}

// record keeps a signed-in visitor's answer, one row per purpose.
func (c *CookieConsent) record(r *http.Request, allowed []string) error {
	if c.cfg.Consents == nil {
		return nil
	}
	subject := c.cfg.Subject(r)
	if subject == "" {
		return nil
	}
	for _, p := range c.cfg.Purposes {
		if err := c.cfg.Consents.Record(r.Context(), subject, p, c.cfg.Version, slices.Contains(allowed, p), "cookie_banner"); err != nil {
			return err
		}
	}
	return nil
}

// The cookie is base64url(version "|" issued "|" purposes) "." base64url(mac).
func (c *CookieConsent) sign(allowed []string) string {
	payload := strconv.Itoa(c.cfg.Version) + "|" + strconv.FormatInt(c.cfg.Now().Unix(), 10) + "|" + strings.Join(allowed, ",")
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(c.mac(payload))
}

func (c *CookieConsent) mac(payload string) []byte {
	m := hmac.New(sha256.New, c.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// read returns the request's answer, and false for none: no cookie, one
// that does not verify, or one for an older version or past MaxAge.
func (c *CookieConsent) read(r *http.Request) (answer, bool) {
	cookie, err := r.Cookie(CookieName)
	if err != nil {
		return answer{}, false
	}
	enc, sig, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return answer{}, false
	}
	raw, err1 := base64.RawURLEncoding.DecodeString(enc)
	mac, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil || !hmac.Equal(mac, c.mac(string(raw))) {
		return answer{}, false
	}
	fields := strings.Split(string(raw), "|")
	if len(fields) != 3 {
		return answer{}, false
	}
	version, err1 := strconv.Atoi(fields[0])
	issued, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil || version != c.cfg.Version || c.cfg.Now().Sub(time.Unix(issued, 0)) > c.cfg.MaxAge {
		return answer{}, false
	}
	var a answer
	for _, p := range strings.Split(fields[2], ",") {
		if slices.Contains(c.cfg.Purposes, p) {
			a.allowed = append(a.allowed, p)
		}
	}
	return a, true
}

// localPath returns target if it is a path on this site, and "/" if not:
// the form's return_to must not send the visitor elsewhere.
func localPath(target string) string {
	// A browser reads ///host and /\host as another host, though Go parses
	// them as paths; url.Parse refuses control characters.
	if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.Contains(target, "\\") {
		return "/"
	}
	if u, err := url.Parse(target); err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return target
}
