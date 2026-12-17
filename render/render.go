package render

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/CloudyKit/jet/v6"
	"github.com/alexedwards/scs/v2"
	"github.com/jimmitjoo/tjo/i18n"
)

type Render struct {
	Renderer string
	RootPath string
	Secure   bool

	// Views is where GoPage reads templates. Nil means RootPath/views on disk.
	Views fs.FS

	Port       string
	ServerName string
	JetViews   *jet.Set
	Session    *scs.SessionManager

	// OnError, when set, is told about every view that failed to render,
	// before the error goes back to the handler. The handlers tjo generates
	// log that error and return, which leaves a 200 with an empty body:
	// tjotest sets this to fail the test instead, and an application can set
	// it to count or report what its handlers let pass.
	OnError func(view string, err error)
}

// failed tells OnError about err, if there is one, and passes it on.
func (g *Render) failed(view string, err error) error {
	if err != nil && g.OnError != nil {
		g.OnError(view, err)
	}
	return err
}

// TemplateData holds data that is automatically passed to all templates.
// These variables are available in your Jet or Go templates:
//
// Automatically Populated (via defaultData):
//   - CSRFToken: CSRF protection token for forms. Use in forms like:
//     <input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
//   - Flash: One-time flash message from session (auto-removed after display)
//   - Error: One-time error message from session (auto-removed after display)
//   - IsAuthenticated: True if "userID" exists in session
//   - Secure: Whether the connection is HTTPS
//   - ServerName: The server name from configuration
//   - Port: The port the server is running on
//
// User-Provided Data Maps:
//   - IntMap: For passing integer values to templates
//   - StringMap: For passing string values to templates
//   - FloatMap: For passing float values to templates
//   - Data: For passing any other data to templates
//
// Example usage in handler:
//
//	td := &render.TemplateData{
//	    StringMap: map[string]string{"title": "My Page"},
//	    Data: map[string]interface{}{"users": users},
//	}
//	h.render(w, r, "users", nil, td)
//
// Example usage in template (Jet):
//
//	<h1>{{ .StringMap.title }}</h1>
//	{{ if .Flash }}<div class="alert">{{ .Flash }}</div>{{ end }}
//	{{ if .Error }}<div class="error">{{ .Error }}</div>{{ end }}
//	<form>
//	    <input type="hidden" name="csrf_token" value="{{ .CSRFToken }}">
//	</form>
type TemplateData struct {
	IsAuthenticated bool                   // True if user is logged in (userID in session)
	IntMap          map[string]int         // Integer values to pass to template
	StringMap       map[string]string      // String values to pass to template
	FloatMap        map[string]float32     // Float values to pass to template
	Data            map[string]interface{} // Any other data to pass to template
	CSRFToken       string                 // CSRF protection token for forms

	// Lang is the negotiated BCP 47 tag, for <html lang="...">.
	Lang string
	// Dir is "ltr" or "rtl", for <html dir="...">. A right-to-left reader
	// needs the layout mirrored, not only the words replaced.
	Dir        string
	Port       string // Server port
	ServerName string // Server name
	Secure     bool   // True if HTTPS
	Error      string // One-time error message (from session)
	Flash      string // One-time flash message (from session)
}

func (g *Render) defaultData(td *TemplateData, r *http.Request) *TemplateData {

	td.Secure = g.Secure
	td.ServerName = g.ServerName
	td.Port = g.Port
	// The token lives in the session, so the renderer reads it from there
	// rather than from a package-level helper that depends on being inside a
	// particular middleware. See csrf.go.
	if g.Session != nil {
		td.CSRFToken = g.Session.GetString(r.Context(), "_csrf_token")
	}

	if g.Session != nil {
		if g.Session.Exists(r.Context(), "userID") {
			td.IsAuthenticated = true
		}

		td.Error = g.Session.PopString(r.Context(), "error")
		td.Flash = g.Session.PopString(r.Context(), "flash")
	}

	printer := i18n.From(r.Context())
	td.Lang = printer.Tag().String()
	td.Dir = string(printer.Dir())

	return td
}

func (g *Render) Page(w http.ResponseWriter, r *http.Request, view string, variables, data interface{}) error {

	switch strings.ToLower(g.Renderer) {
	case "go":
		return g.GoPage(w, r, view, data)
	case "jet":
		return g.JetPage(w, r, view, variables, data)
	default:

	}

	return g.failed(view, errors.New("no rendering engine specified"))
}

// GoPage renders a standard Go template
func (g *Render) GoPage(w http.ResponseWriter, r *http.Request, view string, data interface{}) error {
	return g.failed(view, g.goPage(w, r, view, data))
}

func (g *Render) goPage(w http.ResponseWriter, r *http.Request, view string, data interface{}) error {

	views := g.Views
	if views == nil {
		views = os.DirFS(filepath.Join(g.RootPath, "views"))
	}

	// An fs.FS name is unrooted: "/home" and "./home" are invalid there, and
	// both worked while this built an OS path with Sprintf. Jet's loader
	// (fsLoader in the root package) normalises the same way.
	name := strings.TrimPrefix(path.Clean("/"+view), "/")

	tmpl, err := template.ParseFS(views, name+".page.tmpl")

	if err != nil {
		return err
	}

	td := &TemplateData{}
	if data != nil {
		var ok bool
		td, ok = data.(*TemplateData)
		if !ok {
			return fmt.Errorf("render: data must be *TemplateData, got %T", data)
		}
	}

	// JetPage has always done this; GoPage did not, so .CSRFToken was the
	// empty string in every Go template -- including the hidden input this
	// package's own doc comment tells users to put in their forms.
	td = g.defaultData(td, r)

	// Execute into a buffer rather than directly to w: a template that fails
	// halfway would otherwise have already committed HTTP 200 and partial HTML
	// before the handler can respond with Error500.
	var buf bytes.Buffer
	if err = tmpl.Execute(&buf, td); err != nil {
		return err
	}

	_, err = buf.WriteTo(w)
	return err
}

// JetPage renders a template using the jet templating language
func (g *Render) JetPage(w http.ResponseWriter, r *http.Request, templateName string, variables, data interface{}) error {
	return g.failed(templateName, g.jetPage(w, r, templateName, variables, data))
}

func (g *Render) jetPage(w http.ResponseWriter, r *http.Request, templateName string, variables, data interface{}) error {
	var vars jet.VarMap

	if variables == nil {
		vars = make(jet.VarMap)
	} else {
		vars = variables.(jet.VarMap)
	}

	td := &TemplateData{}
	if data != nil {
		var ok bool
		td, ok = data.(*TemplateData)
		if !ok {
			return fmt.Errorf("render: data must be *TemplateData, got %T", data)
		}
	}

	td = g.defaultData(td, r)

	// Translation reaches a Jet template as variables rather than as global
	// functions, because the language is per request and a Jet set's globals
	// are shared by every request that uses it.
	//
	//	{{ t("auth.invalid_credentials") }}
	//	{{ n("cart.items", count, "count", count) }}
	printer := i18n.From(r.Context())
	vars.Set("t", func(key string, args ...interface{}) string { return printer.T(key, args...) })
	vars.Set("n", func(key string, count int, args ...interface{}) string { return printer.N(key, count, args...) })
	vars.Set("lang", td.Lang)
	vars.Set("dir", td.Dir)

	t, err := g.JetViews.GetTemplate(fmt.Sprintf("%s.jet", templateName))
	if err != nil {
		log.Println(err)
		return err
	}

	// Buffer execution before writing to w so a mid-template error does not
	// commit HTTP 200 with partial HTML before the handler calls Error500.
	var buf bytes.Buffer
	if err = t.Execute(&buf, vars, td); err != nil {
		log.Println(err)
		return err
	}

	_, err = buf.WriteTo(w)
	return err
}
