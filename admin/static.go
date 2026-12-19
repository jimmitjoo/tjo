package admin

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"net/http"
	"time"
)

// The panel's stylesheet and script are files, served under the panel's own
// mount, rather than a <style> block and inline handlers: production sends
// script-src 'self' and style-src 'self', under which an inline style leaves
// the panel unstyled and an inline handler never runs (#253).
//
//go:embed static/panel.css static/panel.js
var staticFiles embed.FS

// staticFile is one embedded file, read and hashed once at init.
type staticFile struct {
	body        []byte
	contentType string
	version     string
}

var static = map[string]staticFile{
	"panel.css": loadStatic("panel.css", "text/css; charset=utf-8"),
	"panel.js":  loadStatic("panel.js", "text/javascript; charset=utf-8"),
}

func loadStatic(name, contentType string) staticFile {
	body, err := staticFiles.ReadFile("static/" + name)
	if err != nil {
		panic("admin: embedded " + name + ": " + err.Error())
	}
	sum := sha256.Sum256(body)
	return staticFile{body: body, contentType: contentType, version: hex.EncodeToString(sum[:6])}
}

// staticURL is where the layout links name: under the mount, with the file's
// hash, so a release that changes the file changes the URL.
func staticURL(mount, name string) string {
	return mount + "/_static/" + name + "?v=" + static[name].version
}

// handleStatic serves an embedded file.
//
// Behind the panel's authorizer, but more widely than any one screen: every
// screen links these files, and an authorizer can grant a screen (an edit
// screen, for one record) while refusing every list. So anybody who may open
// something gets them, and so does any known account the authorizer refuses
// (ErrForbidden), which learns nothing the dashboard's 403 has not told it.
// An anonymous visitor, a panel without an authorizer, and an authorizer
// that answers with an error of its own get 404: the files are not secret,
// but a stylesheet anybody can fetch is a way to find the panel that the
// rest of it refuses to be.
//
// Cached privately: a shared cache must not hand an authorized response to
// somebody else. A URL with the current hash is immutable for a year; any
// other is revalidated against the ETag on every use.
func (p *Panel) handleStatic(w http.ResponseWriter, r *http.Request) {
	ctx := p.context(r)

	nav := p.navFor(ctx)
	if len(nav.Resources) == 0 && len(nav.Pages) == 0 {
		if err := p.allow(ctx, Query{Action: ActionList, Resource: ""}); err != nil && !errors.Is(err, ErrForbidden) {
			p.deny(w, err)
			return
		}
	}

	file, ok := static[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return
	}

	h := w.Header()
	h.Set("Content-Type", file.contentType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", `"`+file.version+`"`)
	if r.URL.Query().Get("v") == file.version {
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "private, no-cache")
	}

	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file.body))
}
