# Frontend assets: Vite and htmx

Tjo renders HTML on the server with `html/template`, and a new project needs
no Node: its stylesheet is plain CSS in `public/`. Two opt-in packages are
there for when you want more, and both use only the standard library:

- **`vite`** writes the `<script>` and `<link>` tags for files Vite built.
  In production they point at the hashed files from Vite's manifest, and in
  development they point at the dev server, with hot reload.
- **`htmx`** reads the headers htmx sends and sets the ones it reads.
  Together with `render.Block`, a handler can answer an htmx request with
  one part of a page.

## Vite

### Configure Vite

Have Vite write a manifest into a directory that `public/` serves:

```js
// vite.config.js
import { defineConfig } from "vite";

export default defineConfig({
  build: {
    manifest: true,          // writes public/build/.vite/manifest.json
    outDir: "public/build",
    emptyOutDir: true,
    rollupOptions: {
      input: ["resources/js/app.js", "resources/css/app.css"],
    },
  },
  server: { port: 5173, strictPort: true },
});
```

`npx vite build` writes the hashed files and the manifest, and `npx vite`
starts the dev server.

### Wire it into the renderer

```go
import (
	"maps"
	"os"

	"github.com/jimmitjoo/tjo/vite"
)

v, err := vite.New(vite.Config{
	Manifest:  os.DirFS("public/build"),
	Base:      "/public/build/",
	Dev:       app.Debug,
	DevServer: os.Getenv("VITE_DEV_SERVER"), // empty: http://localhost:5173
})
if err != nil {
	return err // a missing or broken manifest fails here, at start
}
if app.HTTP.Render.Funcs == nil {
	app.HTTP.Render.Funcs = v.Funcs()
} else {
	maps.Copy(app.HTTP.Render.Funcs, v.Funcs()) // keeps the application's own
}
```

`maps.Copy` into a nil map panics, hence the two branches.

In the layout, name every entry the page needs in one call:

```html
<head>
  {{ vite "resources/js/app.js" "resources/css/app.css" }}
</head>
```

### What it writes

**In production,** from the manifest:
- a `<link rel="stylesheet">` for each CSS file of the entries and of every
  chunk they import;
- a `<script type="module">` for each script entry;
- a `<link rel="modulepreload">` for each chunk the entries import.

Each tag is written once, even when two entries share a chunk, and the import
graph is followed safely when Rollup writes a cycle. A CSS entry gets a
stylesheet link.

**In development,** it writes the dev server's `@vite/client` and then each
entry from the dev server.

**The manifest is read once, in `New`.** An entry that is not in it is an
error, so the page fails to render and `Render.OnError` hears about it,
rather than the page loading without its script.

### What New checks

`New` refuses anything that could leave an attribute or point somewhere
unexpected:
- **`DevServer`** must be an `http` or `https` origin, with no path, query or
  user info.
- **`Base`** must be a path that starts and ends with `/`, or an `https` URL
  whose path does (for a CDN).
- **Every file in the manifest** must be a relative path inside the build: no
  `..`, no scheme, no leading `/`.

Every URL it writes is HTML-escaped.

### Content Security Policy

**In production** the built files are on your own origin, so the default
policy (`script-src 'self'`, `style-src 'self'`) needs no change. No inline
script or style is written. If `Base` is a CDN, add its origin with
`security.ExtendCSP`.

**In development** the dev server is another origin, and its client opens a
websocket. `v.DevCSP()` returns exactly what that needs, and it returns nil
outside development, so production cannot be widened by mistake:

```go
if csp := v.DevCSP(); csp != nil {
	app.HTTP.Router.Use(security.ExtendCSP(csp))
}
```

## htmx

Serve htmx itself from `public/js` (for example `public/js/htmx.min.js`) and
load it with a plain `<script src defer>`.

### One block of a page

Define the part htmx swaps as a named template inside the view:

```html
{{/* views/contacts.html */}}
{{define "pageContent"}}
  <input name="q" hx-get="/contacts" hx-target="#rows" hx-trigger="keyup changed delay:300ms">
  <table><tbody id="rows">{{template "rows" .}}</tbody></table>
{{end}}
{{define "rows"}}{{range .Data}}<tr><td>{{.Name}}</td></tr>{{end}}{{end}}
```

The handler answers htmx with that block and any other request with the page:

```go
func (h *Handlers) Contacts(w http.ResponseWriter, r *http.Request) {
	contacts := h.search(r.URL.Query().Get("q"))
	htmx.Vary(w) // the page and its block share this URL
	var err error
	if htmx.IsRequest(r) {
		err = h.App.HTTP.Render.Block(w, r, "contacts", "rows", contacts)
	} else {
		err = h.App.HTTP.Render.Page(w, r, "contacts", contacts)
	}
	if err != nil {
		http.Error(w, "could not render the page", http.StatusInternalServerError)
	}
}
```

`Block` gives the block the same data as `Page`: `CSRFToken`, `Flash`,
`Lang`, and the `t`, `n` and `can` functions. A form inside a swapped block
therefore still carries its token.

**About Vary:**
- `Block` adds `Vary: HX-Request` to the response and keeps any Vary values
  already there.
- Call `htmx.Vary(w)` before the branch, so the full page says it varies by
  that header too. Otherwise a cache can hand out the fragment as the page.
- A view that does not define the block is an error.

### Request and response headers

**Reading the request:**

| Function | Header |
| --- | --- |
| `htmx.IsRequest(r)` | `HX-Request: true` |
| `htmx.IsBoosted(r)` | `HX-Boosted` |
| `htmx.IsHistoryRestore(r)` | `HX-History-Restore-Request`: answer with the whole page |
| `htmx.Target(r)` | `HX-Target` |
| `htmx.TriggerID(r)`, `htmx.TriggerName(r)` | `HX-Trigger`, `HX-Trigger-Name` |
| `htmx.CurrentURL(r)` | `HX-Current-URL`. It comes from the client: use it to choose what to render, never to authorize |

**Setting the response:**

| Function | Header |
| --- | --- |
| `htmx.Redirect(w, url)` | `HX-Redirect`: a full page load |
| `htmx.Location(w, url)` | `HX-Location`: fetch and swap, without a reload |
| `htmx.PushURL(w, url)`, `htmx.ReplaceURL(w, url)` | `HX-Push-Url`, `HX-Replace-Url` |
| `htmx.Refresh(w)` | `HX-Refresh: true` |
| `htmx.Retarget(w, sel)`, `htmx.Reswap(w, how)`, `htmx.Reselect(w, sel)` | `HX-Retarget`, `HX-Reswap`, `HX-Reselect` |
| `htmx.Trigger(w, events)` | `HX-Trigger`, as JSON so each event can carry detail. `TriggerAfterSwap` and `TriggerAfterSettle` set the after-swap and after-settle versions |

A value with a CR, LF or NUL is refused with `htmx.ErrBadHeaderValue`, because
`net/http` would drop it silently. Set the headers before writing the body.

```go
_ = htmx.Trigger(w, map[string]any{"contactSaved": map[string]int{"id": c.ID}})
```

### htmx under the production CSP

Two htmx defaults collide with `script-src 'self'` and `style-src 'self'`:

- **The indicator style.** htmx injects a `<style>` for `.htmx-indicator`.
  Turn that off, and put the rule in your own stylesheet:

  ```html
  <meta name="htmx-config" content='{"includeIndicatorStyles":false}'>
  ```

  ```css
  .htmx-indicator { opacity: 0; }
  .htmx-request .htmx-indicator, .htmx-request.htmx-indicator { opacity: 1; transition: opacity 200ms ease-in; }
  ```

- **`hx-on` attributes.** These are evaluated code, which the policy blocks.
  Listen for `htmx:*` events in a script file in `public/js` instead:

  ```js
  document.body.addEventListener("htmx:afterSwap", (e) => { /* ... */ });
  ```
