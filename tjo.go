package tjo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/CloudyKit/jet/v6"
	"github.com/dgraph-io/badger/v4"
	"github.com/gomodule/redigo/redis"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/email"
	"github.com/jimmitjoo/tjo/filesystems/miniofilesystem"
	"github.com/jimmitjoo/tjo/filesystems/s3filesystem"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/logging"
	"github.com/jimmitjoo/tjo/otel"
	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/session"
	"github.com/jimmitjoo/tjo/sms"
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

	// Modules (opt-in components)
	Modules *ModuleRegistry

	// Views and Migrations are where templates and migrations are read from.
	// Set them before New to compile both into the binary:
	//
	//	//go:embed views all:migrations
	//	var files embed.FS
	//
	//	views, _ := fs.Sub(files, "views")
	//	migrations, _ := fs.Sub(files, "migrations")
	//	app := &tjo.Tjo{Views: views, Migrations: migrations}
	//
	// Left nil, New reads RootPath/views and RootPath/migrations from disk, as
	// it always has. Each file system is rooted at the directory itself.
	Views      fs.FS
	Migrations fs.FS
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

// New initializes the Tjo framework with optional modules.
// Modules are opt-in components for features like SMS, Email, WebSocket, etc.
// Example:
//
//	app := tjo.Tjo{}
//	app.New(rootPath,
//	    sms.NewModule(),
//	    email.NewModule(),
//	)
func (g *Tjo) New(rootPath string, modules ...Module) error {
	// New used to create nine folders and an empty .env here, and then
	// required that .env even when systemd or a container had already set
	// every variable. An application could not run from its binary alone, nor
	// on a read-only root filesystem (issue #95). The skeleton ships the
	// layout and each tjo make command creates the folder it writes into; a
	// missing .env just means the environment is the configuration.
	err := godotenv.Load(filepath.Join(rootPath, ".env"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	// Load and validate configuration
	g.Config, err = config.Load()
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

	// create loggers
	infoLog, errorLog := g.startLoggers()
	g.Logging.Error = errorLog
	g.Logging.Info = infoLog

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

		db, err := g.OpenDB(g.Config.Database.Type, dsn)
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
	scheduler := cron.New()
	scheduler.Start()
	g.Background.Scheduler = scheduler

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
		g.Logging.Error.Println("JOB_ENABLE_PERSISTENCE is deprecated and ignored: with a database configured, jobs are stored in it")
	}

	g.Background.Jobs = jobs.NewJobManager(jobConfig)

	// connect to redis
	if g.Config.App.Cache == "redis" || g.Config.Session.Type == "redis" {
		g.Data.redisCache = g.createClientRedisCache()
		g.Data.Cache = g.Data.redisCache
		g.Data.redisPool = g.Data.redisCache.Conn
	}

	// connect to badger
	if g.Config.App.Cache == "badger" || g.Config.Session.Type == "badger" {
		badgerCache, err := g.createClientBadgerCache()
		if err != nil {
			return fmt.Errorf("failed to create badger cache: %w", err)
		}
		g.Data.badgerCache = badgerCache
		g.Data.Cache = g.Data.badgerCache
		g.Data.badgerConn = g.Data.badgerCache.Conn

		// start badger garbage collector
		_, err = g.Background.Scheduler.AddFunc("@daily", func() {
			_ = g.Data.badgerCache.Conn.RunValueLogGC(0.7)
		})
		if err != nil {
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

	g.HTTP.Security = defaultSecurityConfig(g.Debug)

	// Setup HTTP router. Must come after InitSession: routes() gates
	// SessionLoad and NoSurf behind a non-nil g.HTTP.Session, so building the
	// router first silently ships every app without session or CSRF middleware.
	g.HTTP.Router, err = g.routes()
	if err != nil {
		return err
	}

	// Setup Jet template engine
	if g.Views == nil {
		g.Views = os.DirFS(filepath.Join(rootPath, "views"))
	}
	if g.Migrations == nil {
		g.Migrations = os.DirFS(filepath.Join(rootPath, "migrations"))
	}

	var views *jet.Set
	if g.Debug {
		views = jet.NewSet(fsLoader{g.Views}, jet.InDevelopmentMode())
	} else {
		views = jet.NewSet(fsLoader{g.Views})
	}
	g.HTTP.JetViews = views

	g.createRenderer()

	// Setup file systems
	g.createFileSystems()

	// The core used to build an SMS provider and a mailer unconditionally,
	// including for apps that had passed the corresponding module -- so
	// registering the email module gave you two mail pipelines. A registered
	// module now owns its subsystem outright.
	registered := make(map[string]bool, len(modules))
	for _, m := range modules {
		registered[m.Name()] = true
	}

	if !registered["sms"] {
		g.Background.SMS = sms.CreateSMSProvider(g.Config.App.SMSProvider)
	}

	if !registered["email"] {
		g.Background.Mail = g.createMailer()

		// The listener gets its own copy of the struct: the same channels, but
		// not the field Shutdown sets to nil, which it used to read while
		// Shutdown wrote it.
		listener := g.Background.Mail
		go listener.ListenForMail()
	}

	// Register and initialize user-provided modules
	for _, m := range modules {
		if err := g.Modules.Register(m); err != nil {
			return fmt.Errorf("failed to register module: %w", err)
		}
	}

	if err := g.Modules.InitializeAll(g); err != nil {
		return err
	}

	return nil
}

func (g *Tjo) Init(p initPaths) error {
	root := p.rootPath
	for _, path := range p.folderNames {
		// create folder if it doesnt exist
		err := g.CreateDirIfNotExists(root + "/" + path)

		if err != nil {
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
		ErrorLog:    g.Logging.Error,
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

	// Start job manager
	if err := g.Background.Jobs.Start(); err != nil {
		if g.Logging.Logger != nil {
			g.Logging.Logger.Error("Failed to start job manager", map[string]interface{}{
				"error": err.Error(),
			})
		} else {
			g.Logging.Error.Printf("Failed to start job manager: %v", err)
		}
	}

	// Start server in goroutine
	go func() {
		if g.Logging.Logger != nil {
			g.Logging.Logger.Info("Starting server", map[string]interface{}{
				"port":    g.Config.Server.Port,
				"version": g.Version,
				"debug":   g.Debug,
			})
		} else {
			g.Logging.Info.Printf("Listening on port %d", g.Config.Server.Port)
		}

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
			if g.Logging.Info != nil {
				g.Logging.Info.Printf("Serving on a socket passed by systemd")
			}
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
					g.Logging.Error.Printf("the plain-HTTP listener on %s stopped: %v", addr, err)
				}
			}()
		}
	}

	// Wait for shutdown signal or server error
	var serverFailed error
	select {
	case err := <-serverErr:
		serverFailed = fmt.Errorf("server error: %w", err)
		if g.Logging.Logger != nil {
			g.Logging.Logger.Error("Server error", map[string]interface{}{
				"error": err.Error(),
			})
		} else {
			g.Logging.Error.Printf("Server error: %v", err)
		}
	case sig := <-quit:
		if g.Logging.Logger != nil {
			g.Logging.Logger.Info("Received shutdown signal", map[string]interface{}{
				"signal": sig.String(),
			})
		} else {
			g.Logging.Info.Printf("Received shutdown signal: %v", sig)
		}
	}

	// Begin graceful shutdown
	if g.Logging.Logger != nil {
		g.Logging.Logger.Info("Shutting down server...")
	} else {
		g.Logging.Info.Println("Shutting down server...")
	}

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
		if g.Logging.Logger != nil {
			g.Logging.Logger.Error("Server forced to shutdown", map[string]interface{}{
				"error": err.Error(),
			})
		} else {
			g.Logging.Error.Printf("Server forced to shutdown: %v", err)
		}
	}

	// Shutdown all other resources
	if err := g.Shutdown(ctx); err != nil {
		if g.Logging.Logger != nil {
			g.Logging.Logger.Error("Error during shutdown", map[string]interface{}{
				"error": err.Error(),
			})
		} else {
			g.Logging.Error.Printf("Error during shutdown: %v", err)
		}
	}

	if g.Logging.Logger != nil {
		g.Logging.Logger.Info("Server shutdown complete")
	} else {
		g.Logging.Info.Println("Server shutdown complete")
	}

	return serverFailed
}

func (g *Tjo) startLoggers() (*log.Logger, *log.Logger) {
	var infoLog *log.Logger
	var errorLog *log.Logger

	infoLog = log.New(os.Stdout, "INFO\t", log.Ldate|log.Ltime)
	errorLog = log.New(os.Stdout, "ERROR\t", log.Ldate|log.Ltime|log.Lshortfile)

	return infoLog, errorLog
}

func (g *Tjo) setupStructuredLogging() {
	// Determine log level from config
	logLevel := logging.ParseLogLevel(g.Config.Logging.Level)

	// Enable JSON logging based on config
	enableJSON := g.Config.Logging.Format != "text"

	// Create structured logger
	g.Logging.Logger = logging.New(logging.Config{
		Level:      logLevel,
		Service:    g.AppName,
		EnableJSON: enableJSON,
	})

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

	// Initialize OpenTelemetry if enabled
	if g.Config.OTel.IsEnabled() {
		g.setupOpenTelemetry()
	}
}

// setupOpenTelemetry initializes the OpenTelemetry provider for distributed tracing.
func (g *Tjo) setupOpenTelemetry() {
	cfg := otel.Config{
		ServiceName:    g.Config.OTel.ServiceName,
		ServiceVersion: g.Config.OTel.ServiceVersion,
		Environment:    g.Config.OTel.Environment,
		Endpoint:       g.Config.OTel.Endpoint,
		Insecure:       g.Config.OTel.Insecure,
		EnableTracing:  true,
		EnableMetrics:  g.Config.OTel.EnableMetrics,
	}

	// Set exporter type
	switch g.Config.OTel.Exporter {
	case "otlp":
		cfg.Exporter = otel.ExporterOTLP
	case "zipkin":
		cfg.Exporter = otel.ExporterZipkin
	case "none":
		cfg.Exporter = otel.ExporterNone
	default:
		cfg.Exporter = otel.ExporterOTLP
	}

	// Set sampler
	switch g.Config.OTel.Sampler {
	case "always":
		cfg.Sampler = otel.SamplerAlways
	case "never":
		cfg.Sampler = otel.SamplerNever
	case "ratio":
		cfg.Sampler = otel.SamplerRatio
		cfg.SampleRatio = g.Config.OTel.SampleRatio
	case "parent":
		cfg.Sampler = otel.SamplerParentBased
	default:
		cfg.Sampler = otel.SamplerAlways
	}

	provider, err := otel.New(cfg)
	if err != nil {
		g.Logging.Logger.Error("Failed to initialize OpenTelemetry", map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	g.Logging.OTel = provider

	g.Logging.Logger.Info("OpenTelemetry initialized", map[string]interface{}{
		"service":  cfg.ServiceName,
		"exporter": string(cfg.Exporter),
		"endpoint": cfg.Endpoint,
		"sampler":  string(cfg.Sampler),
	})
}

func (g *Tjo) createRenderer() {
	myRenderer := render.Render{
		Renderer: g.Config.App.Renderer,
		RootPath: g.RootPath,
		Views:    g.Views,
		Port:     strconv.Itoa(g.Config.Server.Port),
		JetViews: g.HTTP.JetViews,
		Session:  g.HTTP.Session,
	}

	g.HTTP.Render = &myRenderer
}

func (g *Tjo) createMailer() email.Mail {
	m := email.Mail{
		Templates: g.RootPath + "/email",

		Host:       g.Config.Mail.SMTPHost,
		Username:   g.Config.Mail.SMTPUsername,
		Password:   g.Config.Mail.SMTPPassword,
		Encryption: g.Config.Mail.SMTPEncryption,
		Port:       g.Config.Mail.SMTPPort,

		Domain:   g.Config.Mail.Domain,
		From:     g.Config.Mail.FromAddress,
		FromName: g.Config.Mail.FromName,

		Jobs:    make(chan email.Message, 20),
		Results: make(chan email.Result, 20),

		API:    g.Config.Mail.API,
		APIKey: g.Config.Mail.APIKey,
		APIUrl: g.Config.Mail.APIURL,
	}
	return m
}

func (g *Tjo) createClientRedisCache() *cache.RedisCache {
	cacheClient := cache.RedisCache{
		Conn:   g.createRedisPool(),
		Prefix: g.Config.Redis.Prefix,
	}
	return &cacheClient
}

func (g *Tjo) createClientBadgerCache() (*cache.BadgerCache, error) {
	conn, err := g.createBadgerConn()
	if err != nil {
		return nil, err
	}
	cacheClient := cache.BadgerCache{
		Conn: conn,
	}
	return &cacheClient, nil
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

func (g *Tjo) createBadgerConn() (*badger.DB, error) {
	db, err := badger.Open(badger.DefaultOptions(fmt.Sprintf("%s/tmp/badger", g.RootPath)))
	if err != nil {
		return nil, fmt.Errorf("failed to open badger database: %w", err)
	}

	return db, nil
}

// BuildDSN returns the database connection string.
// Deprecated: Use g.Config.Database.DSN(g.RootPath) instead.
func (g *Tjo) BuildDSN() string {
	return g.Config.Database.DSN(g.RootPath)
}

// createFileSystems initializes file storage systems and registers them with the type-safe registry.
func (g *Tjo) createFileSystems() {
	if g.Config.Storage.IsMinIOEnabled() {
		minio := &miniofilesystem.Minio{
			Endpoint:  g.Config.Storage.MinIOEndpoint,
			AccessKey: g.Config.Storage.MinIOAccessKey,
			SecretKey: g.Config.Storage.MinIOSecret,
			UseSSL:    g.Config.Storage.MinIOUseSSL,
			Region:    g.Config.Storage.MinIORegion,
			Bucket:    g.Config.Storage.MinIOBucket,
		}
		g.Data.Files.Register("minio", minio)
	}

	if g.Config.Storage.IsS3Enabled() {
		s3 := &s3filesystem.S3{
			Key:      g.Config.Storage.S3Key,
			Secret:   g.Config.Storage.S3Secret,
			Region:   g.Config.Storage.S3Region,
			Endpoint: g.Config.Storage.S3Endpoint,
			Bucket:   g.Config.Storage.S3Bucket,
		}
		g.Data.Files.Register("s3", s3)
	}
}

// Shutdown gracefully shuts down the application and all its components.
// It stops background services, modules (in reverse order), and closes connections.
func (g *Tjo) Shutdown(ctx context.Context) error {
	var errs []error

	// Stop the job manager first. Jobs in flight get until ctx is done to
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

	// Stop the mail listener started in New(). Nothing closed it before, so
	// the goroutine outlived every shutdown.
	if g.Background.Mail.Jobs != nil {
		close(g.Background.Mail.Jobs)
		g.Background.Mail.Jobs = nil
	}

	// Shutdown modules in reverse order
	if g.Modules != nil {
		if err := g.Modules.ShutdownAll(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	// Shutdown OpenTelemetry (flushes pending spans)
	if g.Logging.OTel != nil {
		if err := g.Logging.OTel.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("otel shutdown: %w", err))
		}
	}

	// Stop the in-memory session store's sweep. Nothing did, so an
	// application that had been shut down kept one goroutine running.
	if g.HTTP != nil {
		session.Stop(g.HTTP.Session)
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

	// Close Badger connection
	if g.Data.badgerConn != nil {
		if err := g.Data.badgerConn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("badger close: %w", err))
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

// fsLoader serves Jet templates from an fs.FS. Jet asks for absolute,
// slash-separated paths ("/layouts/base.jet"); fs.FS wants them unrooted.
type fsLoader struct{ fsys fs.FS }

func (l fsLoader) name(template string) string {
	return strings.TrimPrefix(path.Clean("/"+template), "/")
}

func (l fsLoader) Exists(template string) bool {
	info, err := fs.Stat(l.fsys, l.name(template))
	return err == nil && !info.IsDir()
}

func (l fsLoader) Open(template string) (io.ReadCloser, error) {
	return l.fsys.Open(l.name(template))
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
	if err := queue.Migrate(ctx); err != nil {
		return fmt.Errorf("job queue migration: %w", err)
	}

	workflows := jobs.NewWorkflows(db, dialect)
	if err := workflows.Migrate(ctx); err != nil {
		return fmt.Errorf("workflow migration: %w", err)
	}

	cfg.NewQueue = func(name string) jobs.Queue {
		if name == cfg.DefaultQueue {
			return queue
		}
		return jobs.NewSQLQueue(db, name, dialect)
	}

	// MaxQueueSize protects memory. A table does not need it, and checking it
	// would cost a COUNT on every enqueue.
	cfg.MaxQueueSize = 0

	g.Background.Queue = queue
	g.Background.Workflows = workflows
	return nil
}
