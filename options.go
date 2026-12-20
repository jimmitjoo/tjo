package tjo

import (
	"io/fs"
	"os"
	"time"
)

// Option configures an application built with New.
type Option func(*Tjo)

// New builds an application rooted at rootPath: it reads the configuration,
// opens what it names (the database, cache, sessions and the rest) and
// initializes the modules given with WithModules. Options apply in order,
// and a later one replaces an earlier one.
//
//	//go:embed views all:migrations
//	var files embed.FS
//
//	views, _ := fs.Sub(files, "views")
//	migrations, _ := fs.Sub(files, "migrations")
//	app, err := tjo.New(rootPath,
//		tjo.WithViews(views),
//		tjo.WithMigrations(migrations),
//		tjo.WithModules(email.NewModule()),
//	)
func New(rootPath string, opts ...Option) (*Tjo, error) {
	g := &Tjo{}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	modules := g.modules
	g.modules = nil
	// The deprecated method holds the initialization until v0.25.0 removes
	// it; then its body moves here.
	if err := g.New(rootPath, modules...); err != nil {
		return nil, err
	}
	return g, nil
}

// WithViews reads templates from fsys, rooted at the views directory itself,
// for instance views compiled into the binary with embed. Nil, the default,
// reads RootPath/views from disk.
func WithViews(fsys fs.FS) Option {
	return func(g *Tjo) { g.Views = fsys }
}

// WithMigrations reads migrations from fsys, rooted at the migrations
// directory itself. Nil, the default, reads RootPath/migrations from disk.
func WithMigrations(fsys fs.FS) Option {
	return func(g *Tjo) { g.Migrations = fsys }
}

// WithEnv reads the configuration from lookup, which has the signature of
// os.LookupEnv, instead of .env and the process environment. Two
// applications in one process can then be configured differently, which is
// how tjotest runs them in parallel tests. Nil, the default, reads .env and
// the process.
func WithEnv(lookup func(key string) (string, bool)) Option {
	return func(g *Tjo) { g.Env = lookup }
}

// WithClock makes now the application's time source: request contexts carry
// it (see the clock package), and the SQL cache and job queue read it. Nil,
// the default, is time.Now. tjotest sets a clock tests can move.
func WithClock(now func() time.Time) Option {
	return func(g *Tjo) { g.Clock = now }
}

// WithModules adds opt-in modules, such as email.NewModule(), initialized in
// the order given once the core services are ready. It may be given more
// than once.
func WithModules(modules ...Module) Option {
	return func(g *Tjo) { g.modules = append(g.modules, modules...) }
}

// Getenv looks key up where the application reads its configuration: the
// lookup given with WithEnv, or else the process environment, which New has
// loaded .env into.
func (g *Tjo) Getenv(key string) (string, bool) {
	if g != nil && g.Env != nil {
		return g.Env(key)
	}
	return os.LookupEnv(key)
}

// Now is the current time by the application's clock: the one given with
// WithClock, or else time.Now.
func (g *Tjo) Now() time.Time {
	if g != nil && g.Clock != nil {
		return g.Clock()
	}
	return time.Now()
}
