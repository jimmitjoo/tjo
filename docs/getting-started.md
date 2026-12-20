# Getting Started

Tjo is a batteries-included web framework for Go built on `net/http`, chi, and
the standard library. Everything in your application is plain Go code you own:
handlers, models, policies, and migrations are generated into your project by
the `tjo` CLI.

## Install the CLI

Tjo requires Go 1.26 or later. Install the `tjo` command-line tool:

```bash
go install github.com/jimmitjoo/tjo/cmd/tjo@latest
tjo version
```

## Create a new application

Scaffold a project with `tjo new` (or choose a starter template with `-t`):

```bash
tjo new myapp
cd myapp
```

Available starter templates:

| Flag | Starter |
|---|---|
| *(default)* | Full-stack web app with sessions, CSRF, `html/template` + htmx views (no Node), and SQLite/Postgres/MySQL support |
| `-t inertia` | Inertia.js + React + Vite starter with typed Go handlers (needs Node; see [inertia.md](inertia.md)) |
| `-t api` | JSON REST API with typed `api.Handle` endpoints, OpenAPI 3.1, and JWT/bearer auth |
| `-t blog` | Multi-post blog with authentication, full-text search, and rich views |
| `-t saas` | Multi-tenant SaaS starter with organizations, roles, and Stripe billing |
| `-t shop` | Storefront with products, variants, cart, stock reservations, payments, and PDF receipts |

Generate authentication, handlers, models, policies, events, and factories with
`tjo make`:

```bash
tjo make auth
tjo make model Article
tjo make handler Article
tjo make policy Article
tjo migrate up
```

## Wire routes, validation, and queries

A Tjo application is a regular Go `main` package using chi routes,
`validate.Bind`, and `database.NewQueryBuilder`:

```go
package main

import (
	"errors"
	"net/http"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/validate"
)

type CreateArticle struct {
	Title string `json:"title" form:"title" validate:"required,min=3,max=140"`
	Body  string `json:"body" form:"body" validate:"required,min=10"`
}

type Article struct {
	ID    int64  `db:"id" json:"id"`
	Title string `db:"title" json:"title"`
	Body  string `db:"body" json:"body"`
}

func registerRoutes(app *tjo.Tjo) {
	app.HTTP.Router.Get("/articles", func(w http.ResponseWriter, r *http.Request) {
		qb := database.NewQueryBuilder(app.Data.DB.Pool)
		articles, err := database.All[Article](r.Context(), qb.Table("articles").OrderBy("id", "DESC"))
		if err != nil {
			api.Error(w, http.StatusInternalServerError, "DB_ERROR", "could not load articles", nil)
			return
		}
		api.JSON(w, http.StatusOK, articles)
	})

	app.HTTP.Router.Post("/articles", func(w http.ResponseWriter, r *http.Request) {
		in, err := validate.Bind[CreateArticle](app.Validate, r)
		var invalid validate.Errors
		if errors.As(err, &invalid) {
			api.Invalid(w, invalid)
			return
		}
		if err != nil {
			api.Error(w, http.StatusBadRequest, "BAD_REQUEST", "invalid request body", nil)
			return
		}
		qb := database.NewQueryBuilder(app.Data.DB.Pool)
		id, err := qb.Table("articles").InsertGetID(r.Context(), map[string]any{
			"title": in.Title,
			"body":  in.Body,
		})
		if err != nil {
			api.Error(w, http.StatusInternalServerError, "DB_ERROR", "could not save article", nil)
			return
		}
		api.JSON(w, http.StatusCreated, Article{ID: id, Title: in.Title, Body: in.Body})
	})
}
```

## Run and test

Start the development server with live reload:

```bash
tjo serve --watch
```

Test your real router, sessions, clock, and mail fake with `tjotest`:

```go
package myapp_test

import (
	"net/http"
	"testing"

	"github.com/jimmitjoo/tjo/tjotest"
)

func TestHealthEndpoint(t *testing.T) {
	app := tjotest.New(t)
	app.Router().Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	res := app.Get("/health")
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.Code)
	}
}
```

## Next steps

- [Configuration](configuration.md): environment variables, embedded views/migrations, and security defaults
- [Query builder](query-builder.md): fluent SQL queries across SQLite, PostgreSQL, MySQL, and MariaDB
- [Validation](validation.md): declarative struct validation, forms, and JSON binding
- [Authorization](authorization.md): gates, typed policies, and template `can` checks
- [Testing](testing.md): parallel tests, fake clocks, factories, and assertions on jobs/events/mail
- [Upgrading](upgrading.md): version-by-version upgrade guide index
- [API Reference](https://pkg.go.dev/github.com/jimmitjoo/tjo): complete Go package documentation on pkg.go.dev
