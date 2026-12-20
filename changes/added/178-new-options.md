- **`tjo.New(rootPath, opts...)` builds an application from options (#178).**
  `tjo.WithViews`, `tjo.WithMigrations`, `tjo.WithEnv`, `tjo.WithClock` and
  `tjo.WithModules` replace setting fields before `New`. `app.Getenv(key)` and
  `app.Now()` read the configuration and the clock afterwards, with the
  process environment and `time.Now` when none was given. New projects,
  `tjo make auth` and the starters use them. `tjotest` adds `WithMigrations`,
  `WithViews` and `WithEnv(key, value)`, which overrides one setting on top of
  tjotest's own.
