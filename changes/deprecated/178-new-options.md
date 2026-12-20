- **`(*tjo.Tjo).New(rootPath, modules...)` and the fields `Views`,
  `Migrations`, `Env` and `Clock` (#178).** They keep working, and are removed
  in v0.25.0. Upgrading:
  - `app := &tjo.Tjo{Views: views, Migrations: migrations}` and
    `err := app.New(path, email.NewModule())` become
    `app, err := tjo.New(path, tjo.WithViews(views), tjo.WithMigrations(migrations), tjo.WithModules(email.NewModule()))`.
  - Reading `app.Env(key)` becomes `app.Getenv(key)`, and `app.Clock` becomes
    `app.Now`, which is never nil.
  - In tests, `tjotest.New(t, func(g *tjo.Tjo) { g.Migrations = m })` becomes
    `tjotest.New(t, tjotest.WithMigrations(m))`.
