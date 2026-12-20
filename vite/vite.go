// Package vite writes the tags for assets Vite built: the hashed files from
// its manifest in production, and the dev server's in development (#176).
// It is opt in, reads the manifest once at start, and depends on nothing but
// the standard library. An application without Node does not use it.
//
//	v, err := vite.New(vite.Config{
//	    Manifest:  os.DirFS("public/build"), // Vite's build.outDir
//	    Base:      "/public/build/",          // where that directory is served
//	    Dev:       app.Debug,
//	    DevServer: "http://localhost:5173",
//	})
//	if app.HTTP.Render.Funcs == nil {
//	    app.HTTP.Render.Funcs = v.Funcs() // {{ vite "resources/js/app.js" }}
//	} else {
//	    maps.Copy(app.HTTP.Render.Funcs, v.Funcs()) // keeps the application's own
//	}
//
// vite.config.js sets build.manifest to true and build.outDir to
// public/build, and lists the same entries in build.rollupOptions.input.
// docs/frontend.md has the whole setup, the CSP included.
package vite

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/url"
	"strings"
)

// DefaultDevServer is Vite's own default.
const DefaultDevServer = "http://localhost:5173"

// Config says where the build is and whether to use the dev server.
type Config struct {
	// Manifest is the build directory, Vite's build.outDir. The manifest is
	// read from .vite/manifest.json (Vite 5 and later), or manifest.json.
	// It is not read in Dev.
	Manifest fs.FS
	// Base is the URL path the build directory is served at, such as
	// "/public/build/", or an https origin and path for a CDN.
	Base string
	// Dev writes tags for the dev server instead of the build.
	Dev bool
	// DevServer is the dev server's origin, DefaultDevServer when empty.
	DevServer string
}

// Vite writes asset tags. Its methods are safe for concurrent use.
type Vite struct {
	base     string
	dev      bool
	devURL   *url.URL
	manifest map[string]chunk
}

type chunk struct {
	File    string   `json:"file"`
	Src     string   `json:"src"`
	IsEntry bool     `json:"isEntry"`
	Imports []string `json:"imports"`
	CSS     []string `json:"css"`
}

// New reads the manifest, unless cfg.Dev, and checks every path in it: a
// missing or broken manifest fails at start rather than on a page.
func New(cfg Config) (*Vite, error) {
	v := &Vite{dev: cfg.Dev}
	if cfg.Dev {
		raw := cfg.DevServer
		if raw == "" {
			raw = DefaultDevServer
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || unsafe(raw) {
			return nil, fmt.Errorf("vite: DevServer must be an http(s) origin such as %s, with no path, query or user; it is %q", DefaultDevServer, raw)
		}
		u.Path = ""
		v.devURL = u
		return v, nil
	}

	base, err := checkBase(cfg.Base)
	if err != nil {
		return nil, err
	}
	v.base = base
	if cfg.Manifest == nil {
		return nil, errors.New("vite: Manifest is the build directory, and it is nil")
	}
	data, err := fs.ReadFile(cfg.Manifest, ".vite/manifest.json")
	if errors.Is(err, fs.ErrNotExist) {
		data, err = fs.ReadFile(cfg.Manifest, "manifest.json")
	}
	if err != nil {
		return nil, fmt.Errorf("vite: reading the manifest (run the Vite build with build.manifest: true): %w", err)
	}
	if err := json.Unmarshal(data, &v.manifest); err != nil {
		return nil, fmt.Errorf("vite: the manifest is not valid JSON: %w", err)
	}
	for key, c := range v.manifest {
		for _, p := range append([]string{c.File}, c.CSS...) {
			if !relativePath(p) {
				return nil, fmt.Errorf("vite: the manifest's %q has the path %q, which is not a relative path in the build", key, p)
			}
		}
	}
	return v, nil
}

// checkBase accepts a path that starts and ends with "/", or an https URL
// whose path does, with nothing that could leave an attribute.
func checkBase(raw string) (string, error) {
	if raw == "" {
		return "", errors.New(`vite: Base is the URL path the build is served at, such as "/public/build/"`)
	}
	u, err := url.Parse(raw)
	ok := err == nil && !unsafe(raw) && u.RawQuery == "" && u.Fragment == "" && u.User == nil && u.Opaque == "" &&
		strings.HasSuffix(u.Path, "/") && strings.HasPrefix(u.Path, "/") &&
		((u.Scheme == "" && u.Host == "") || (u.Scheme == "https" && u.Host != ""))
	if !ok {
		return "", fmt.Errorf(`vite: Base must be a path such as "/public/build/" or an https URL ending in "/"; it is %q`, raw)
	}
	return raw, nil
}

// relativePath is a path inside the build: no scheme, no leading slash, no
// "..", nothing that could leave an attribute.
func relativePath(p string) bool {
	if p == "" || unsafe(p) || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	if i := strings.IndexAny(p, ":/"); i >= 0 && p[i] == ':' {
		return false // a scheme, such as javascript:
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return false
		}
	}
	return true
}

func unsafe(s string) bool {
	return strings.ContainsAny(s, "\"'<> `\t\r\n\x00")
}

// Funcs is the template function {{ vite "entry" ... }}, for Render.Funcs.
func (v *Vite) Funcs() template.FuncMap {
	return template.FuncMap{"vite": v.Tags}
}

// Tags is the HTML for these entries, as the manifest's keys name them
// (the paths in build.rollupOptions.input). Call it once a page, with every
// entry: in Dev it also loads the dev server's client.
//
// In production it writes, for all the entries together and each tag once,
// a stylesheet link for every CSS file of the entries and of the chunks they
// import, a module script for each script entry, and a modulepreload link
// for every chunk they import. A CSS entry is a stylesheet link. An entry
// the manifest does not have is an error, so the page fails to render
// rather than load without its script.
func (v *Vite) Tags(entries ...string) (template.HTML, error) {
	for _, e := range entries {
		if !relativePath(e) {
			return "", fmt.Errorf("vite: entry %q is not a relative path", e)
		}
	}
	var b strings.Builder
	if v.dev {
		origin := v.devURL.String()
		fmt.Fprintf(&b, `<script type="module" src="%s"></script>`, template.HTMLEscapeString(origin+"/@vite/client"))
		for _, e := range entries {
			if isCSS(e) {
				fmt.Fprintf(&b, `<link rel="stylesheet" href="%s">`, template.HTMLEscapeString(origin+"/"+e))
				continue
			}
			fmt.Fprintf(&b, `<script type="module" src="%s"></script>`, template.HTMLEscapeString(origin+"/"+e))
		}
		return template.HTML(b.String()), nil
	}

	var css, scripts, preloads []string
	seen := map[string]bool{}
	add := func(list *[]string, file string) {
		if !seen[file] {
			seen[file] = true
			*list = append(*list, file)
		}
	}
	visited := map[string]bool{}
	var walk func(key string, entry bool) error
	walk = func(key string, entry bool) error {
		if visited[key] {
			return nil // a chunk imported twice, or in a cycle
		}
		visited[key] = true
		c, ok := v.manifest[key]
		if !ok {
			if entry {
				return fmt.Errorf("vite: %q is not in the manifest: add it to build.rollupOptions.input and build again", key)
			}
			return fmt.Errorf("vite: the manifest's import %q is not in it", key)
		}
		switch {
		case entry && isCSS(c.File):
			add(&css, c.File)
		case entry:
			add(&scripts, c.File)
		default:
			add(&preloads, c.File)
		}
		for _, f := range c.CSS {
			add(&css, f)
		}
		for _, imp := range c.Imports {
			if err := walk(imp, false); err != nil {
				return err
			}
		}
		return nil
	}
	for _, e := range entries {
		if err := walk(e, true); err != nil {
			return "", err
		}
	}
	for _, f := range css {
		fmt.Fprintf(&b, `<link rel="stylesheet" href="%s">`, template.HTMLEscapeString(v.base+f))
	}
	for _, f := range scripts {
		fmt.Fprintf(&b, `<script type="module" src="%s"></script>`, template.HTMLEscapeString(v.base+f))
	}
	for _, f := range preloads {
		fmt.Fprintf(&b, `<link rel="modulepreload" href="%s">`, template.HTMLEscapeString(v.base+f))
	}
	return template.HTML(b.String()), nil
}

func isCSS(p string) bool {
	for _, ext := range []string{".css", ".scss", ".sass", ".less", ".styl", ".stylus", ".pcss", ".postcss"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}

// DevCSP is what the production CSP needs for the dev server, for
// security.ExtendCSP: its origin for scripts and styles, and its origin and
// websocket for the client's hot reload. It is nil outside Dev, so the
// production policy cannot be widened by mistake.
func (v *Vite) DevCSP() map[string][]string {
	if !v.dev {
		return nil
	}
	origin := v.devURL.Scheme + "://" + v.devURL.Host
	ws := "ws://" + v.devURL.Host
	if v.devURL.Scheme == "https" {
		ws = "wss://" + v.devURL.Host
	}
	return map[string][]string{
		"script-src":  {origin},
		"style-src":   {origin},
		"connect-src": {origin, ws},
	}
}
