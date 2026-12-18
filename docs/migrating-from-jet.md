# Migrating from Jet to `html/template`

In v0.17.0, Tjo removed `github.com/CloudyKit/jet/v6` and standardized on Go's
standard library `html/template` backed by `fs.FS`. Every view renders through
one method, `Render.Page(w, r, view, data)`, with in-memory template caching in
production (`DEBUG=false`), automatic reloading in development (`DEBUG=true`),
context-aware escaping, and typed Go structs for page data.

## Checklist

1. Remove any `github.com/CloudyKit/jet/v6` imports from your handlers and run
   `go mod tidy`.
2. Update every `Render.Page(w, r, view, vars, data)` call to
   `Render.Page(w, r, view, data)` (four arguments instead of five).
3. Rename `.jet` files under `views/` to `.html` and convert their syntax using
   the table below.
4. Update `tailwind.config.js` (`content: ["./views/**/*.{html,js}"]`),
   `.air.toml` (`include_ext`), and `.env` (`RENDERER=go`, or omit `RENDERER`).
5. Run `go test ./...` and exercise every view.

## Syntax table (Jet to `html/template`)

| Construct | Jet (`.jet`) | `html/template` (`.html`) |
|---|---|---|
| Layout inheritance | `{{ extends "./layouts/base.jet" }}` | Automatic: `views/layouts/*.html` is parsed with every page when the page only defines `{{ define }}` blocks |
| Define a block in layout | `{{ yield pageContent() }}` | `{{ block "pageContent" . }}{{ end }}` |
| Override a block in page | `{{ block pageContent() }}...{{ end }}` | `{{ define "pageContent" }}...{{ end }}` |
| Include a partial | `{{ include "./partials/nav.jet" }}` | `{{ template "nav" . }}` (from `views/partials/*.html` with `{{ define "nav" }}...{{ end }}`) |
| Conditionals | `{{ if x == "a" }}...{{ else if y > 0 }}...{{ else }}...{{ end }}` | `{{ if eq .Data.X "a" }}...{{ else if gt .Data.Y 0 }}...{{ else }}...{{ end }}` |
| Loops | `{{ range items }}{{ .Name }}{{ end }}` | `{{ range .Data.Items }}{{ .Name }}{{ end }}` |
| Loops with variable | `{{ range _, p := SocialProviders }}{{ p.Name }}{{ end }}` | `{{ range .Data.SocialProviders }}{{ .Name }}{{ end }}` (or `{{ range $p := .Data.SocialProviders }}{{ $p.Name }}{{ end }}`) |
| Accessing root inside `range` | `{{ .CSRFToken }}` or top-level var | `{{ $.CSRFToken }}` (`$` is always the root `TemplateData`) |
| Translations (`t` / `n`) | `{{ t("login.title") }}` / `{{ n("cart.items", count, "count", count) }}` | `{{ t "login.title" }}` / `{{ n "cart.items" .Data.Count "count" .Data.Count }}` |
| Checking presence (`isset`) | `{{ if isset(flash) }}{{ flash }}{{ end }}` | `{{ if .Flash }}{{ .Flash }}{{ end }}` (or `{{ if .Data.CurrentSubscription }}`) |
| Variable assignment | `{{ title := .Data.Title }}` | `{{ $title := .Data.Title }}` |
| Request defaults | `{{ lang }}`, `{{ dir }}`, `{{ .CSRFToken }}`, `{{ .Flash }}`, `{{ .Error }}` | `{{ .Lang }}`, `{{ .Dir }}`, `{{ .CSRFToken }}`, `{{ .Flash }}`, `{{ .Error }}` |
| Page data | `jet.VarMap` or `.StringMap.title` / `.Data["title"]` | Typed struct fields under `.Data` (for example `{{ .Data.Title }}`) |
| Unescaped HTML (`| raw`) | `{{ x | raw }}` | `{{ .Data.X }}` (escaped by default). For content you trust and have sanitized yourself, pass a `template.HTML` field from Go; never use `template.HTML` with untrusted user input |
| Trusted `data:` URLs (e.g. QR PNG) | `<img src="data:image/png;base64,{{ qrCode }}">` | Pass `template.URL("data:image/png;base64," + qrCode)` in Go and write `<img src="{{ .Data.QRCode }}">` |

> Note on `data:` URLs: `html/template` sanitizes untrusted URL schemes in
> `src`/`href` attributes to `#ZgotmplZ`. For server-generated `data:` URIs
> (such as the 2FA setup QR image), wrap the full URI in `template.URL` in the
> handler.

## Layout and view: before and after

### `views/layouts/base`

Before (`views/layouts/base.jet`):

```html
<!doctype html>
<html lang="{{ lang }}" dir="{{ dir }}" class="min-h-screen">
<head>
    <meta charset="UTF-8">
    <meta name="csrf_token" content="{{.CSRFToken}}">
    <title>{{yield browserTitle()}}</title>
    <link href="/public/css/styles.css" rel="stylesheet">
    {{yield css()}}
</head>
<body class="min-h-screen bg-gray-50">
    <div class="container mx-auto">
        {{if .Flash}}
            <div class="bg-gray-900 py-2.5 px-6 text-white">{{.Flash}}</div>
        {{end}}
        {{if .Error}}
            <div class="bg-red-700 py-2.5 px-6 text-white">{{.Error}}</div>
        {{end}}
        {{yield pageContent()}}
    </div>
    {{yield js()}}
</body>
</html>
```

After (`views/layouts/base.html`):

```html
{{define "base"}}<!doctype html>
<html lang="{{.Lang}}" dir="{{.Dir}}" class="min-h-screen">
<head>
    <meta charset="UTF-8">
    <meta name="csrf_token" content="{{.CSRFToken}}">
    <title>{{block "browserTitle" .}}Tjo{{end}}</title>
    <link href="/public/css/styles.css" rel="stylesheet">
    {{block "css" .}}{{end}}
</head>
<body class="min-h-screen bg-gray-50">
    <div class="container mx-auto">
        {{if .Flash}}
            <div class="bg-gray-900 py-2.5 px-6 text-white">{{.Flash}}</div>
        {{end}}
        {{if .Error}}
            <div class="bg-red-700 py-2.5 px-6 text-white">{{.Error}}</div>
        {{end}}
        {{block "pageContent" .}}{{end}}
    </div>
    {{block "js" .}}{{end}}
</body>
</html>{{end}}
```

### `views/home`

Before (`views/home.jet`):

```html
{{extends "./layouts/base.jet"}}

{{block browserTitle()}}Tjo{{end}}

{{block pageContent()}}
    <div class="py-24 sm:py-32">
        <div class="mx-auto max-w-2xl text-center">
            <h1 class="text-3xl font-bold text-gray-900">Tjo</h1>
            <p class="text-gray-500 mt-5">Go build something awesome</p>
        </div>
    </div>
{{end}}
```

After (`views/home.html`):

```html
{{define "browserTitle"}}Tjo{{end}}

{{define "pageContent"}}
    <div class="py-24 sm:py-32">
        <div class="mx-auto max-w-2xl text-center">
            <h1 class="text-3xl font-bold text-gray-900">Tjo</h1>
            <p class="text-gray-500 mt-5">Go build something awesome</p>
        </div>
    </div>
{{end}}
```

If a view file contains standalone HTML instead of `{{define}}` blocks (or if
no `layouts/base.html` exists), `Render.Page` executes the view file directly.

## Handler `Render.Page` signature: before and after

`Render.Page` dropped the Jet `variables` parameter and no longer requires
wrapping data in `*render.TemplateData` maps (`IntMap`, `StringMap`,
`FloatMap`, `Data map[string]interface{}`):

```go
// Before (v0.16.0 and earlier)
func (g *Render) Page(w http.ResponseWriter, r *http.Request, view string, variables, data interface{}) error

// After (v0.17.0)
func (g *Render) Page(w http.ResponseWriter, r *http.Request, view string, data any) error
```

Before:

```go
func (h *Handlers) UserLogin(w http.ResponseWriter, r *http.Request) {
    vars := make(jet.VarMap)
    vars.Set("SocialProviders", h.SocialProviders())

    err := h.App.HTTP.Render.Page(w, r, "login", vars, nil)
    if err != nil {
        h.App.Logging.Error.Println("error rendering login:", err)
        h.App.Error500(w, r)
    }
}
```

After:

```go
func (h *Handlers) UserLogin(w http.ResponseWriter, r *http.Request) {
    err := h.App.HTTP.Render.Page(w, r, "login", struct {
        SocialProviders []SocialProvider
    }{
        SocialProviders: h.SocialProviders(),
    })
    if err != nil {
        h.App.Logging.Logger.Error("error rendering login", map[string]interface{}{"error": err.Error()})
        h.App.Error500(w, r)
    }
}
```

Pass `nil` when a view needs only the automatic request-derived fields
(`CSRFToken`, `Flash`, `Error`, `IsAuthenticated`, `Lang`, `Dir`).

## What happens if a `.jet` file is left behind

It does not silently 404 or render an empty 200. When `Render.Page(w, r, "orders/show", data)`
cannot find `orders/show.html` (or `.gohtml` / `.page.tmpl`):

- If `orders/show.jet` is still present in `Views`, `Page` returns an error
  wrapping `fs.ErrNotExist` that names both files:
  `render: view "orders/show" not found as orders/show.html, found legacy orders/show.jet (Jet was removed in v0.17.0; convert it to orders/show.html): file does not exist`.
- If neither exists, `Page` returns an error wrapping `fs.ErrNotExist` that
  names the view:
  `render: view "orders/show" not found: file does not exist`.
- Generated handlers log the error and answer HTTP 500 via `h.App.Error500`,
  and tests built with `tjotest.New(t)` fail immediately through
  `Render.OnError`.
