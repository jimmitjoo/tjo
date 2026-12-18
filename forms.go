package tjo

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/validate"
)

// maxOldValue keeps a flashed field small: a cookie-backed session holds about
// 4 KB in all, and a textarea can be larger than that on its own.
const maxOldValue = 1024

// RedirectWithErrors sends a form that failed validation back to "to" with
// 303 See Other. The next page rendered there gets errs as .Errors and what
// was typed as .Old, once:
//
//	<input name="email" value="{{ index .Old "email" }}">
//	{{ with index .Errors "email" }}<p class="error">{{ . }}</p>{{ end }}
//
// Fields named like passwords, secrets or tokens, files and values over 1 KB
// are not flashed back.
func (g *Tjo) RedirectWithErrors(w http.ResponseWriter, r *http.Request, to string, errs validate.Errors) {
	if g.HTTP != nil && g.HTTP.Session != nil {
		ctx := r.Context()
		// JSON strings rather than maps: a session store encodes values with
		// gob, and a map in an interface needs gob.Register in every app.
		if b, err := json.Marshal(errs); err == nil {
			g.HTTP.Session.Put(ctx, render.SessionErrorsKey, string(b))
		}
		if b, err := json.Marshal(oldInput(r)); err == nil {
			g.HTTP.Session.Put(ctx, render.SessionOldKey, string(b))
		}
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func oldInput(r *http.Request) map[string]string {
	old := map[string]string{}
	for name, values := range r.PostForm {
		lower := strings.ToLower(name)
		if len(values) == 0 || strings.Contains(lower, "password") || strings.Contains(lower, "csrf") ||
			strings.Contains(lower, "secret") || strings.Contains(lower, "token") {
			continue
		}
		if v := values[0]; len(v) <= maxOldValue {
			old[name] = v
		}
	}
	return old
}
