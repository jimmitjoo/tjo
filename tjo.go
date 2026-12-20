package tjo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/logging"
	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/scheduler"
	"github.com/jimmitjoo/tjo/session"
	"github.com/jimmitjoo/tjo/validate"
	"github.com/joho/godotenv"
	"github.com/robfig/cron/v3"
)

// version is injected at build time via ldflags
var version = "dev"

// Tjo is the main framework struct that orchestrates all components.
// It uses composition to organize functionality into focused services:
// - Logging: structured logging, metrics, and health monitoring
// - HTTP: routing, sessions, and template rendering
// - Data: database, caching, and file storage
// - Background: job processing, scheduling, mail, and SMS
// - Modules: optional components (SMS, Email, WebSocket, OTel, etc.)
type Tjo struct {
	// Core configuration
	AppName       string
	Debug         bool
	Version       string
	RootPath      string
	EncryptionKey string
	Server        Server
	Config        *config.Config

	// Services (composed)
	Logging    *LoggingService
	HTTP       *HTTPService
	Data       *DataService
	Background *BackgroundService

	// Validate checks request structs against their validate tags, and has
	// the database for unique and exists when one is configured. See
	// validate.Bind and RedirectWithErrors.
	Validate *validate.Validator

	// Schedule coordinates recurring tasks with OnOneInstance,
	// WithoutOverlapping, job queue dispatch and missed-run recovery. Backed by
	// Data.Cache (when it implements cache.Locker) and Background.Jobs.
	Schedule *scheduler.Scheduler

	// Events dispatches events to their listeners; queued listeners run on
	// Background.Jobs. See the events package.
	Events *events.Dispatcher

	// Modules (opt-in components)
	Modules *ModuleRegistry

	csrfExemptMu    sync.RWMutex
	csrfExemptPaths map[string]bool

	// Views is where templates are read from, rooted at the views directory
	// itself. Left nil, New reads RootPath/views from disk.
	//
	// Deprecated: pass WithViews to New. The field is removed in v0.25.0.
	Views fs.FS

	// Migrations is where migrations are read from, rooted at the migrations
	// directory itself. Left nil, New reads RootPath/migrations from disk.
	//
	// Deprecated: pass WithMigrations to New. The field is removed in v0.25.0.
	Migrations fs.FS

	// Env is where configuration is read instead of .env and the process
	// environment, with the signature of os.LookupEnv.
	//
	// Deprecated: pass WithEnv to New, and read the configuration with
	// Getenv.
	Env func(key string) (string, bool)

	// Clock is the application's time source. Nil is time.Now.
	//
	// Deprecated: pass WithClock to New, and read the time with Now.
	Clock func() time.Time

	// modules are the ones WithModules gave, until New initializes them.
	modules []Module

	mailPreviewsOnce sync.Once
	mailPreviews     *mailPreviews
}

type Server struct {
	ServerName string
	Port       string
	Secure     bool
	URL        string

	// TLS serves HTTPS from this binary. Nil, and nothing happens: the common
	// deployment terminates TLS upstream and this framework speaks cleartext
	// HTTP/2 to the proxy. See TLSConfig.
	TLS *TLSConfig
}

// New initializes the application with optional modules, reading the
// fields set before it.
//
// Deprecated: use the function New with options:
//
//	app, err := tjo.New(rootPath, tjo.WithModules(sms.NewModule(), email.NewModule()))
//
// The method is removed in v0.25.0.
func (g *Tjo) New(rootPath string, modules ...Module) error {
	// New used to create nine folders and an empty .env here, and then
	// required that .env even when systemd or a container had already set
	// every variable. An application could not run from its binary alone, nor
	// on a read-only root filesystem (issue #95). The skeleton ships the
	// layout and each tjo make command creates the folder it writes into; a
	// missing .env just means the environment is the configuration.
	// An application given its configuration as Env reads nothing from the
	// process: not .env, which godotenv would load into the process
	// environment, and not the environment itself.
	// Modules a WithModules option set come first, ahead of those passed
	// here, whichever New was called: tjotest, for one, applies options and
	// then calls this method with its fake mail and SMS.
	if len(g.modules) > 0 {
		modules = append(append([]Module(nil), g.modules...), modules...)
		g.modules = nil
	}
	var err error
	if g.Env == nil {
		err = godotenv.Load(filepath.Join(rootPath, ".env"))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// Load and validate configuration
	if g.Env != nil {
		g.Config, err = config.LoadFrom(g.Env)
	} else {
		g.Config, err = config.Load()
	}
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}
	if err := g.Config.RequireEncryptionKey(); err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}

	// Identity has to be set before anything reads it. setupStructuredLogging
	// stamps AppName and Version onto every log line and every health check,
	// and it used to run while all three were still zero values.
	g.Debug = g.Config.App.Debug
	g.Version = version
	g.RootPath = rootPath
	g.AppName = g.Config.App.Name

	// Initialize module registry
	g.Modules = NewModuleRegistry()

	// Initialize services
	g.Logging = &LoggingService{}
	g.HTTP = &HTTPService{}
	g.Data = NewDataService() // Has actual initialization logic
	g.Background = &BackgroundService{}

	// Initialize structured logger early so startup warnings and errors use it
	g.initLogger()

	// connect to database
	if g.Config.Database.IsEnabled() {
		dsn := g.Config.Database.DSN(rootPath)

		// New used to create RootPath/data, so a relative SQLite name always
		// had a directory, and a deploy into a fresh release directory got a
		// new, empty database there without a word. SQLite's own error for a
		// missing directory is "unable to open database file", so name it.
		//
		// Only for a name resolved under RootPath/data, the case New used to
		// create a directory for. An absolute path or a file: URI is the
		// application's own choice, and filepath.Dir of "file:/x/app.db" is
		// not a directory anyone could create.
		if t := g.Config.Database.Type; t == "sqlite" || t == "sqlite3" {
			if name := g.Config.Database.Name; !strings.HasPrefix(name, "/") && !strings.Contains(name, ":") {
				dir := filepath.Join(rootPath, "data")
				if _, statErr := os.Stat(dir); statErr != nil {
					return fmt.Errorf("SQLite database directory %s does not exist: create it, or set DATABASE_NAME to an absolute path outside the release", dir)
				}
			}
		}

		db, err := g.OpenDB(context.Background(), g.Config.Database.Type, dsn)
		if err != nil {
			return fmt.Errorf("failed to connect to database: %w", err)
		}

		dbConfig := Database{
			DataType:    g.Config.Database.Type,
			Pool:        db,
			TablePrefix: g.Config.Database.TablePrefix,
		}
		g.Data.DB = dbConfig
	}

	// Start it: this was created, given a daily badger GC job below, and
	// exposed through BackgroundService.ScheduleCron -- but never started, so
	// badger never reclaimed value-log space and every user cron silently
	// no-opped while returning an entry ID.
	cronSched := cron.New()
	cronSched.Start()
	g.Background.Scheduler = cronSched

	// initialize job manager
	jobConfig := jobs.DefaultManagerConfig()
	jobConfig.DefaultWorkers = g.Config.Jobs.Workers

	// With a database, the queue is the database (issue #98). This used to
	// wire the in-memory queue regardless, so queued jobs died with the
	// process and a workflow was lost at its first Sleep, while SQLQueue, the
	// queue the docs describe, was wired by nothing. MemoryQueue remains for
	// applications without a database.
	if g.Data.DB.Pool != nil {
		if err := g.setupSQLQueue(jobConfig); err != nil {
			return err
		}
	}
	if g.Config.Jobs.EnablePersistence {
		g.Logging.Logger.Warn("JOB_ENABLE_PERSISTENCE is deprecated and ignored: with a database configured, jobs are stored in it")
	}

	g.Background.Jobs = jobs.NewJobManager(jobConfig)

	// connect to redis
	if g.Config.App.Cache == "redis" || g.Config.Session.Type == "redis" {
		g.Data.redisCache = g.createClientRedisCache()
		g.Data.Cache = g.Data.redisCache
		g.Data.redisPool = g.Data.redisCache.Conn
	}

	if g.Config.App.Cache == "database" || g.Config.App.Cache == "sql" {
		if err := g.setupSQLCache(); err != nil {
			return err
		}
	}

	// Structured logging registers health checks against the database and
	// Redis handles, so it has to run after both are connected -- otherwise
	// the nil guards inside it are always false and /health reports an empty
	// check set forever.
	g.setupStructuredLogging()

	g.Server = Server{
		ServerName: g.Config.Server.ServerName,
		Port:       strconv.Itoa(g.Config.Server.Port),
		Secure:     g.Config.Server.Secure,
		URL:        g.Config.Server.URL,
	}

	// create a session
	sess := session.Session{
		CookieLifetime: strconv.Itoa(g.Config.Cookie.Lifetime),
		CookiePersist:  strconv.FormatBool(g.Config.Cookie.Persist),
		CookieName:     g.Config.Cookie.Name,
		SessionType:    g.Config.Session.Type,
		CookieDomain:   g.Config.Cookie.Domain,
		CookieSecure:   strconv.FormatBool(g.Config.Cookie.Secure),
		DBPool:         g.Data.DB.Pool,
		DBType:         g.Config.Database.Type,
	}

	if g.Config.Session.Type == "redis" {
		sess.RedisPool = g.Data.redisCache.Conn
	}

	g.HTTP.Session, err = sess.InitSession()
	if err != nil {
		return fmt.Errorf("session setup: %w", err)
	}
	g.EncryptionKey = g.Config.App.EncryptionKey

	g.HTTP.Security = defaultSecurityConfig(g.Debug, g.getenv("CORS_ALLOWED_ORIGINS"))

	// Setup HTTP router. Must come after InitSession: routes() gates
	// SessionLoad and CSRF behind a non-nil g.HTTP.Session, so building the
	// router first silently ships every app without session or CSRF middleware.
	g.HTTP.Router, err = g.routes()
	if err != nil {
		return err
	}

	// Setup view and migration file systems
	if g.Views == nil {
		g.Views = os.DirFS(filepath.Join(rootPath, "views"))
	}
	if g.Migrations == nil {
		g.Migrations = os.DirFS(filepath.Join(rootPath, "migrations"))
	}

	g.createRenderer()

	g.Events = events.New(g.Background.Jobs)

	if g.Data.DB.Pool != nil {
		g.Validate = validate.New(validate.WithDB(g.Data.DB.Pool, g.Config.Database.Type))
	} else {
		g.Validate = validate.New()
	}

	// Mail and SMS until a module provides them: an error on send rather
	// than a nil interface or a silent drop.
	g.Background.Mail = noMailer{}
	g.Background.SMS = noSMSSender{}

	// Modules plug in what they provide: mail, SMS, cache, file storage,
	// tracing. The core used to build each of these itself, which is why it
	// imported every implementation (issue #97).
	for _, m := range modules {
		if err := g.Modules.Register(m); err != nil {
			return fmt.Errorf("failed to register module: %w", err)
		}
	}

	if err := g.Modules.InitializeAll(g); err != nil {
		return err
	}

	if err := g.requireConfiguredServices(); err != nil {
		return err
	}

	// Wire the distributed scheduler after modules have initialized so any
	// module-provided cache (and Redis/SQL cache configured above) is ready.
	var schedOpts []scheduler.Option
	if g.Data.Cache != nil {
		schedOpts = append(schedOpts, scheduler.WithCache(g.Data.Cache))
	}
	if g.Background.Jobs != nil {
		schedOpts = append(schedOpts, scheduler.WithEnqueuer(g.Background.Jobs))
	}
	g.Schedule = scheduler.New(schedOpts...)
	g.Background.schedule = g.Schedule

	return nil
}

func (g *Tjo) Init(p initPaths) error {
	root := p.rootPath
	for _, dir := range p.folderNames {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			return err
		}
	}

	return nil
}

// ListenAndServe starts the web server with graceful shutdown support.
// It handles SIGINT and SIGTERM signals to gracefully stop the server,
// waiting for in-flight requests to complete before shutting down.
// Returns an error if the server fails to start or encounters a fatal error.
func (g *Tjo) ListenAndServe() error {
	// HTTP/2 including h2c, so Server-Sent Events are usable.
	//
	// Under HTTP/1.1 browsers cap concurrent connections to an origin at six,
	// and an SSE response never completes -- so six open streams deadlock every
	// other request to that origin, including stylesheets and form posts. Under
	// HTTP/2 one connection multiplexes hundreds of streams.
	//
	// UnencryptedHTTP2 matters because the common deployment is TLS terminated
	// at a proxy, which then speaks cleartext to this server. Without it that
	// hop falls back to HTTP/1.1 and the six-connection limit returns, having
	// looked correctly configured the whole time. Added in Go 1.24; no
	// third-party h2c wrapper needed.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	protocols.SetUnencryptedHTTP2(true)

	// HTTPS, when the application asked for it. Built before anything starts,
	// so a bad certificate path or a missing host policy is a start-up error
	// rather than a listener that is up and cannot answer.
	tlsSettings, acmeChallenge, err := g.Server.TLS.tlsConfig()
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:        fmt.Sprintf(":%d", g.Config.Server.Port),
		ErrorLog:    g.Logging.ErrorLog(),
		Handler:     g.HTTP.Router,
		Protocols:   protocols,
		IdleTimeout: 30 * time.Second,
		ReadTimeout: 30 * time.Second,
		TLSConfig:   tlsSettings,
		// No WriteTimeout: it is an absolute deadline from the start of the
		// request, not an idle timeout, so it cuts every stream at ten minutes
		// regardless of activity. Streams bound individual writes with
		// Stream.SetWriteDeadline instead; ReadTimeout and IdleTimeout still
		// cover the slow-client cases this was reaching for.
	}

	// Channel for shutdown signals
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// Channel for server errors
	serverErr := make(chan error, 1)

	// Start job manager and distributed scheduler
	if err := g.Background.Jobs.Start(); err != nil {
		g.Logging.Logger.Error("Failed to start job manager", map[string]interface{}{
			"error": err.Error(),
		})
	}
	if g.Schedule != nil {
		g.Schedule.Start()
	}

	// Start server in goroutine
	go func() {
		g.Logging.Logger.Info("Starting server", map[string]interface{}{
			"port":    g.Config.Server.Port,
			"version": g.Version,
			"debug":   g.Debug,
		})

		// Prefer a socket systemd already owns. That socket outlives the
		// process, so connections arriving during a restart queue in the kernel
		// backlog instead of being refused -- which is the entire zero-downtime
		// mechanism behind `tjo deploy`, and it needs no proxy and no draining.
		//
		// Falling back to ListenAndServe means running outside systemd, which is
		// every development machine.
		listeners, err := socketActivatedListeners()
		if err != nil {
			serverErr <- err
			return
		}

		if len(listeners) > 0 {
			g.Logging.Logger.Info("Serving on a socket passed by systemd")
			notifyReady()
			if err := srv.Serve(listeners[0]); err != nil && err != http.ErrServerClosed {
				serverErr <- err
			}
			return
		}

		notifyReady()

		if tlsSettings != nil {
			// The certificates are already in TLSConfig, from a file or from
			// autocert's GetCertificate, so the file arguments are empty.
			srv.Addr = g.Server.TLS.addr()
			if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				serverErr <- err
			}
			return
		}

		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	// The plain-HTTP listener, which redirects and -- with autocert -- answers
	// ACME challenges. Its failure is logged rather than fatal: a port 80
	// already in use costs the HTTP-01 challenge and the redirect, and
	// TLS-ALPN-01 still obtains certificates on 443.
	var redirectServer *http.Server
	if tlsSettings != nil {
		if addr := g.Server.TLS.redirectAddr(); addr != "" {
			redirectFailed := make(chan error, 1)
			redirectServer = g.serveRedirect(addr, acmeChallenge, redirectFailed)

			go func() {
				if err := <-redirectFailed; err != nil {
					g.Logging.Logger.Error("Plain-HTTP listener stopped", map[string]interface{}{
						"addr":  addr,
						"error": err.Error(),
					})
				}
			}()
		}
	}

	// Wait for shutdown signal or server error
	var serverFailed error
	select {
	case err := <-serverErr:
		serverFailed = fmt.Errorf("server error: %w", err)
		g.Logging.Logger.Error("Server error", map[string]interface{}{
			"error": err.Error(),
		})
	case sig := <-quit:
		g.Logging.Logger.Info("Received shutdown signal", map[string]interface{}{
			"signal": sig.String(),
		})
	}

	// Begin graceful shutdown
	g.Logging.Logger.Info("Shutting down server...")

	// Create context with timeout for graceful shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The redirect listener first, and without waiting: it serves redirects and
	// ACME challenges, so there is nothing in flight worth draining, and
	// leaving it up would keep answering while the real server is going away.
	if redirectServer != nil {
		redirectServer.Close()
	}

	// Shutdown HTTP server first (waits for in-flight requests)
	if err := srv.Shutdown(ctx); err != nil {
		g.Logging.Logger.Error("Server forced to shutdown", map[string]interface{}{
			"error": err.Error(),
		})
	}

	// Shutdown all other resources
	if err := g.Shutdown(ctx); err != nil {
		g.Logging.Logger.Error("Error during shutdown", map[string]interface{}{
			"error": err.Error(),
		})
	}

	g.Logging.Logger.Info("Server shutdown complete")

	return serverFailed
}

func (g *Tjo) initLogger() {
	logLevel := logging.ParseLogLevel(g.Config.Logging.Level)
	enableJSON := g.Config.Logging.Format != "text"

	g.Logging.Logger = logging.New(logging.Config{
		Level:      logLevel,
		Service:    g.AppName,
		EnableJSON: enableJSON,
	})
	g.Logging.Error = g.Logging.Logger.StdLogger(logging.ErrorLevel)
	g.Logging.Info = g.Logging.Logger.StdLogger(logging.InfoLevel)

	// Packages that never see LoggingService (jobs, websocket, render and the
	// like) log through log/slog, and setting the slog default also captures
	// the standard log package, third-party libraries included. Without this
	// those lines came out plain next to the JSON ones and a log shipper
	// dropped them (#135).
	slog.SetDefault(slog.New(g.Logging.Logger.Handler()))
}

func (g *Tjo) setupStructuredLogging() {
	logLevel := logging.ParseLogLevel(g.Config.Logging.Level)
	enableJSON := g.Config.Logging.Format != "text"

	// Create metric registry and application metrics
	g.Logging.Metrics = logging.NewMetricRegistry()

	g.Logging.App = logging.NewApplicationMetrics()
	g.Logging.App.Register(g.Logging.Metrics)

	// Create health monitor with version
	g.Logging.Health = logging.NewHealthMonitor(g.Version)

	// Add default health checks
	if g.Data.DB.Pool != nil {
		g.Logging.Health.AddCheck("database", logging.DatabaseHealthChecker(func() error {
			return g.Data.DB.Pool.Ping()
		}))
	}

	if g.Data.redisCache != nil {
		g.Logging.Health.AddCheck("redis", logging.RedisHealthChecker(func() error {
			conn := g.Data.redisCache.Conn.Get()
			defer conn.Close()
			_, err := conn.Do("PING")
			return err
		}))
	}

	// Log startup message
	g.Logging.Logger.Info("Structured logging initialized", map[string]interface{}{
		"version":   g.Version,
		"app_name":  g.AppName,
		"debug":     g.Debug,
		"log_level": logLevel.String(),
		"json_logs": enableJSON,
	})
}

func (g *Tjo) createRenderer() {
	myRenderer := render.Render{
		RootPath:   g.RootPath,
		Views:      g.Views,
		Debug:      g.Debug,
		Port:       strconv.Itoa(g.Config.Server.Port),
		ServerName: g.Config.Server.ServerName,
		Secure:     g.Config.Server.Secure,
		Session:    g.HTTP.Session,
	}

	g.HTTP.Render = &myRenderer
}

func (g *Tjo) createClientRedisCache() *cache.RedisCache {
	cacheClient := cache.RedisCache{
		Conn:   g.createRedisPool(),
		Prefix: g.Config.Redis.Prefix,
	}
	return &cacheClient
}

func (g *Tjo) createRedisPool() *redis.Pool {
	return &redis.Pool{
		MaxIdle:     3,
		MaxActive:   10000,
		IdleTimeout: 240 * time.Second,
		Dial: func() (redis.Conn, error) {
			c, err := redis.Dial("tcp", fmt.Sprintf("%s:%d", g.Config.Redis.Host, g.Config.Redis.Port))

			if err != nil {
				return nil, err
			}

			if g.Config.Redis.Password != "" {
				if _, err := c.Do("AUTH", g.Config.Redis.Password); err != nil {
					closeError := c.Close()
					if closeError != nil {
						return nil, closeError
					}
					return nil, err
				}
			}

			return c, err
		},

		TestOnBorrow: func(c redis.Conn, t time.Time) error {
			_, err := c.Do("PING")
			return err
		},
	}
}

// Shutdown gracefully shuts down the application and all its components.
// It stops background services, modules (in reverse order), and closes connections.
func (g *Tjo) Shutdown(ctx context.Context) error {
	var errs []error

	// Stop the distributed scheduler before the job manager and cache/DB pools
	// so no new tasks enqueue jobs or lose their overlap lock during shutdown.
	if g.Schedule != nil {
		if err := g.Schedule.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("scheduler stop: %w", err))
		}
	}

	// Stop the job manager next. Jobs in flight get until ctx is done to
	// finish, and what is still running then goes back to the queue.
	if g.Background.Jobs != nil {
		if err := g.Background.Jobs.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("job manager stop: %w", err))
		}
	}

	// Stop cron scheduler
	if g.Background.Scheduler != nil {
		g.Background.Scheduler.Stop()
	}

	// Shutdown modules in reverse order
	if g.Modules != nil {
		if err := g.Modules.ShutdownAll(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	// Stop the session store's cleanup sweep and SQL cache sweep before closing
	// the database pool.
	if g.HTTP != nil {
		session.Stop(g.HTTP.Session)
	}
	if g.Data != nil && g.Data.sqlCache != nil {
		g.Data.sqlCache.StopCleanup()
	}

	// Close database connection
	if g.Data.DB.Pool != nil {
		if err := g.Data.DB.Pool.Close(); err != nil {
			errs = append(errs, fmt.Errorf("database close: %w", err))
		}
	}

	// Close Redis connection
	if g.Data.redisPool != nil {
		if err := g.Data.redisPool.Close(); err != nil {
			errs = append(errs, fmt.Errorf("redis close: %w", err))
		}
	}

	if len(errs) == 0 {
		return nil
	}

	if len(errs) == 1 {
		return errs[0]
	}

	errMsg := "shutdown errors:"
	for _, err := range errs {
		errMsg += "\n  - " + err.Error()
	}
	return fmt.Errorf("%s", errMsg)
}

// GetModule returns a module by name, or nil if not registered.
// Use type assertion to get the concrete module type.
//
// Example:
//
//	if m := app.GetModule("sms"); m != nil {
//	    smsModule := m.(*sms.Module)
//	    smsModule.Send("+1234567890", "Hello!", false)
//	}
func (g *Tjo) GetModule(name string) Module {
	if g.Modules == nil {
		return nil
	}
	return g.Modules.Get(name)
}

// HasModule checks if a module is registered.
func (g *Tjo) HasModule(name string) bool {
	if g.Modules == nil {
		return false
	}
	return g.Modules.Has(name)
}

// setupSQLQueue creates the job and workflow tables and points every queue
// name at the database.
func (g *Tjo) setupSQLQueue(cfg *jobs.ManagerConfig) error {
	db := g.Data.DB.Pool
	dialect := jobs.DialectSQLite
	switch g.Config.Database.Type {
	case "postgres", "postgresql", "pgx":
		dialect = jobs.DialectPostgres
	case "mysql", "mariadb":
		dialect = jobs.DialectMySQL
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	queue := jobs.NewSQLQueue(db, cfg.DefaultQueue, dialect)
	if g.Clock != nil {
		queue.SetClock(g.Clock)
	}
	if err := queue.Migrate(ctx); err != nil {
		return fmt.Errorf("job queue migration: %w", err)
	}

	workflows := jobs.NewWorkflows(db, dialect)
	if err := workflows.Migrate(ctx); err != nil {
		return fmt.Errorf("workflow migration: %w", err)
	}

	batches := jobs.NewBatches(db, dialect, queue)
	if err := batches.Migrate(ctx); err != nil {
		return fmt.Errorf("batch migration: %w", err)
	}

	cfg.NewQueue = func(name string) jobs.Queue {
		if name == cfg.DefaultQueue {
			return queue
		}
		q := jobs.NewSQLQueue(db, name, dialect)
		if g.Clock != nil {
			q.SetClock(g.Clock)
		}
		q.SetBatches(batches)
		return q
	}

	// MaxQueueSize protects memory. A table does not need it, and checking it
	// would cost a COUNT on every enqueue.
	cfg.MaxQueueSize = 0

	g.Background.Queue = queue
	g.Background.Workflows = workflows
	g.Background.Batches = batches
	return nil
}

// setupSQLCache wires a database-backed cache (tjo_cache and tjo_cache_locks)
// when CACHE=database (or CACHE=sql) is configured.
func (g *Tjo) setupSQLCache() error {
	if g.Data.DB.Pool == nil {
		return errors.New("CACHE=database requires a configured database (DATABASE_TYPE)")
	}
	dialect := cache.DialectSQLite
	switch g.Config.Database.Type {
	case "postgres", "postgresql", "pgx":
		dialect = cache.DialectPostgres
	case "mysql", "mariadb":
		dialect = cache.DialectMySQL
	}

	prefix := g.Config.Redis.Prefix
	if prefix == "" && g.AppName != "" {
		prefix = strings.ToLower(g.AppName) + ":"
	}

	sqlCache := cache.NewSQLCache(g.Data.DB.Pool, dialect, prefix)
	if g.Clock != nil {
		sqlCache.SetClock(g.Clock)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sqlCache.Migrate(ctx); err != nil {
		return fmt.Errorf("cache migration: %w", err)
	}
	sqlCache.StartCleanup(5 * time.Minute)
	g.Data.sqlCache = sqlCache
	g.Data.Cache = sqlCache
	return nil
}

// getenv reads a variable from Env when it is set, else from the process.
func (g *Tjo) getenv(key string) string {
	if g.Env != nil {
		v, _ := g.Env(key)
		return v
	}
	return os.Getenv(key)
}

type initPaths struct {
	rootPath    string
	folderNames []string
}
