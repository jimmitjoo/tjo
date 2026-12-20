# Inertia

The opt-in `inertia` package lets a `tjo` application render React, Vue, or
Svelte pages with server-side routing and typed Go handlers, without writing a
separate REST API.

Applications that do not import `github.com/jimmitjoo/tjo/inertia` link none of
it.

## How it works

1. On a **first visit** (no `X-Inertia: true` header), `Adapter.Render` renders
   a root `html/template` view through `render.Render` containing:
   ```html
   <div id="app" data-page="{{ .Data.PageJSON }}"></div>
   ```
   Go's `html/template` escapes `.Data.PageJSON` automatically in HTML attribute
   context, so no inline `<script>` or `template.HTML` is needed under `tjo`'s
   production Content Security Policy (`script-src 'self'`, `style-src 'self'`).
2. On subsequent **Inertia visits** (`X-Inertia: true`), `Adapter.Render`
   answers with `Content-Type: application/json; charset=utf-8`,
   `X-Inertia: true`, and the JSON page object (`component`, `props`, `url`,
   `version`).
3. Both responses append `X-Inertia` to `Vary` so HTTP caches and the browser's
   back-forward cache never serve JSON to a full-page visit or HTML to an XHR.

## Wiring with `vite` and `render.Render`

```go
v, err := vite.New(vite.Config{
    Manifest:  os.DirFS("public/build"),
    Base:      "/public/build/",
    Dev:       app.Debug,
    DevServer: vite.DefaultDevServer,
})
if err != nil {
    return err
}
if app.HTTP.Render.Funcs == nil {
    app.HTTP.Render.Funcs = v.Funcs()
} else {
    maps.Copy(app.HTTP.Render.Funcs, v.Funcs())
}

// Compute a static asset version from the built manifest once at startup;
// leave empty in Dev so Vite HMR does not trigger 409 reloads.
assetVersion := ""
if !app.Debug {
    if raw, err := os.ReadFile("public/build/.vite/manifest.json"); err == nil {
        sum := sha256.Sum256(raw)
        assetVersion = hex.EncodeToString(sum[:8])
    }
}

in, err := inertia.New(inertia.Config{
    Render:   app.HTTP.Render,
    RootView: "app", // views/app.html
    Version:  assetVersion,
})
if err != nil {
    return err
}
```

Root template (`views/app.html`):

```html
<!doctype html>
<html lang="{{ .Lang }}" dir="{{ .Dir }}">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{ if .Data.Data }}{{ .Data.Data.Title }}{{ else }}App{{ end }}</title>
  {{ vite "src/main.tsx" }}
</head>
<body>
  <div id="app" data-page="{{ .Data.PageJSON }}"></div>
</body>
</html>
```

Because `inertia` renders through `render.Render`, the root template gets
`Debug` reloads, template caching, `vite`, `t`, `n`, `can`, `.Lang`, `.Dir`,
and `Render.OnError` automatically.

## Middleware order, shared props, and CSRF

Mount `in.Middleware` **outside** any `inertia.Share` middleware that pops
one-time session flashes: when a stale `X-Inertia-Version` triggers a `409
Conflict` reload, `in.Middleware` stops before `Share` runs so the flash
survives the full-page reload.

`tjo` uses session-backed CSRF tokens via `X-CSRF-Token` rather than a readable
`XSRF-TOKEN` cookie. Wrap `csrf_token`, `flash`, and `errors` in
`inertia.AlwaysFunc` inside `inertia.Share` so they are evaluated only when a
handler actually calls `Render` (a redirecting route never consumes a flash or
error, and a handler that calls `tjo.RotateCSRFToken` before rendering directly
ships the newly rotated token):

```go
r.Group(func(ir chi.Router) {
    ir.Use(in.Middleware)
    ir.Use(inertia.Share(func(req *http.Request) inertia.Props {
        return inertia.Props{
            "csrf_token": inertia.AlwaysFunc(func(context.Context) (any, error) {
                return tjo.CSRFToken(app.HTTP.Session, req), nil
            }),
            "flash": inertia.AlwaysFunc(func(ctx context.Context) (any, error) {
                return app.HTTP.Session.PopString(ctx, "flash"), nil
            }),
            "errors": inertia.AlwaysFunc(func(ctx context.Context) (any, error) {
                return popSessionErrors(app.HTTP.Session, ctx), nil
            }),
        }
    }))

    ir.Get("/tasks", handlers.ListTasks)
    ir.Post("/tasks", handlers.CreateTask)
    ir.Delete("/tasks/{id}", handlers.DeleteTask)
})
```

Client-side CSRF hook (`src/main.tsx`):

```ts
import { router } from '@inertiajs/react'

let csrfToken = ''

router.on('navigate', (event) => {
  const tok = event.detail.page.props.csrf_token
  if (typeof tok === 'string') csrfToken = tok
})

router.on('before', (event) => {
  if (csrfToken) {
    event.detail.visit.headers['X-CSRF-Token'] = csrfToken
  }
})
```

Multiple `inertia.Share` middlewares compose in mount order (outer first, inner
overrides outer, per-handler props override shared props). Returned maps are
copied and never mutated.

## Props and partial reloads

`inertia.Props` is an alias for `map[string]any` (zero reflection; `nil`
marshals as `{}`). Prop evaluation and partial reload inclusion are controlled
by explicit wrappers:

| Value | Full visit | Partial reload (`only` / `except`) |
|---|---|---|
| Plain value `v` | Included | Included if selected and not excluded |
| `inertia.Lazy(fn)` | Evaluated & included | Evaluated only if selected and not excluded |
| `inertia.Optional(fn)` | Skipped (not called) | Evaluated only when listed in `X-Inertia-Partial-Data` and not excluded |
| `inertia.Always(v)` / `inertia.AlwaysFunc(fn)` | Included | Always included (ignores `only` and `except`) |

All callbacks have one signature: `func(context.Context) (any, error)`. Bare
functions placed in `Props` fail closed with an error naming the prop key rather
than silently falling through to a JSON error.

Partial reloads apply only when `X-Inertia: true` and
`X-Inertia-Partial-Component` matches the rendered component, on top-level prop
keys.

## Redirects, validation errors, and error bags

- **303 after `PUT`, `PATCH`, `DELETE`**: `in.Middleware` rewrites `302 Found`
  to `303 See Other` on Inertia `PUT`, `PATCH`, and `DELETE` requests so the
  browser follows the redirect with `GET`.
- **External / hard redirects**: call `inertia.Location(w, r, target)` to send
  `409 Conflict` with `X-Inertia-Location` on Inertia visits (and `302` on
  ordinary visits). Targets containing CR, LF, or NUL fail with
  `inertia.ErrBadHeaderValue`.
- **Validation errors**: `validate.Errors` is `map[string]string` and marshals
  directly as Inertia's `errors` object. On a validation failure across PRG
  (`POST` -> `303` -> `GET`), flash the **flat** `validate.Errors` into the
  session and redirect `303`: the browser keeps `X-Inertia-Error-Bag` on the
  followed `GET`, where `Adapter.Render` nests non-empty `props["errors"]`
  under that bag name once (leaving empty errors as `{}`). Only read
  `inertia.ErrorBag(r)` on `POST` if your session store explicitly keys
  multiple bags apart without using `Render`'s nesting.

## CSP and Vite dev note

In production (`DEBUG=false`), `<div id="app" data-page="{{ .Data.PageJSON }}"></div>`
and `{{ vite "resources/js/app.tsx" }}` require no inline scripts or styles and pass
`tjo`'s default production CSP (`script-src 'self'; style-src 'self'`).

Two client-side CSP details to keep in mind:

- **Disable Inertia's injected progress `<style>`**: pass
  `progress: { includeCSS: false }` to `createInertiaApp` (or `progress: false`).
  By default Inertia injects an inline `<style>` tag into `<head>`, which
  `style-src 'self'` blocks in production.
- **Vite dev server (`DEBUG=true`)**: use `vite.DevCSP()` with
  `security.ExtendCSP` as described in [docs/frontend.md](frontend.md). Note
  that `@vitejs/plugin-react` injects a small inline Fast Refresh preamble in
  dev mode; production builds (`vite build`) emit external module scripts only.

## Starter template

Scaffold a working React + Vite + Inertia application with:

```bash
tjo new myapp -t inertia -d sqlite
cd myapp
tjo make auth
npm ci && npm run build
./myapp migrate
```

The starter wires `vite.New`, `inertia.New`, `X-CSRF-Token` forwarding, a
`tasks` table across SQLite, PostgreSQL, MySQL and MariaDB, and a `/tasks` page
showing `validate.Errors` as Inertia props, partial reloads, and `PATCH`/`DELETE`
303 redirects. Node is required for this starter only.

## Protocol scope

`Page` emits the core Inertia fields (`component`, `props`, `url`, `version`).
Inertia v2 optional page fields (`deferredProps`, `mergeProps`,
`encryptHistory`, `clearHistory`) are not emitted yet; Inertia v2 clients treat
their absence as disabled.
