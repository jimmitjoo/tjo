// Package config provides structured configuration with validation for Tjo applications.
// It groups related configuration into logical sections and validates all values at startup.
package config

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

// Config holds all application configuration grouped by domain.
// Use Load() to create a validated Config from environment variables.
type Config struct {
	// parseErrors are malformed values LoadFrom saw, reported by Validate.
	parseErrors []string

	App      AppConfig
	Server   ServerConfig
	Database DatabaseConfig
	Redis    RedisConfig
	Session  SessionConfig
	Cookie   CookieConfig
	Mail     MailConfig
	Storage  StorageConfig
	Logging  LoggingConfig
	Jobs     JobsConfig
	OTel     OTelConfig
}

// AppConfig holds core application settings
type AppConfig struct {
	Name          string
	Debug         bool
	EncryptionKey string
	Renderer      string
	Cache         string // redis, badger, or empty
	SMSProvider   string // SMS provider name
}

// ServerConfig holds HTTP server settings
type ServerConfig struct {
	Port       int
	ServerName string
	URL        string
	Secure     bool
}

// DatabaseConfig holds database connection settings
type DatabaseConfig struct {
	Type        string
	Host        string
	Port        int
	User        string
	Password    string
	Name        string
	SSLMode     string
	TablePrefix string

	// TestDSN is an internal override populated by tjotest.New via the
	// application's Env (TJOTEST_DSN) so per-test databases preserve every
	// user DSN option without reading platform-injected DATABASE_URL (#401).
	TestDSN string
}

// RedisConfig holds Redis connection settings
type RedisConfig struct {
	Host     string
	Port     int
	Password string
	Prefix   string
}

// SessionConfig holds session management settings
type SessionConfig struct {
	Type string // cookie, redis, database, badger
}

// CookieConfig holds cookie settings
type CookieConfig struct {
	Name     string
	Lifetime int // in minutes
	Persist  bool
	Secure   bool
	Domain   string
}

// MailConfig holds email settings
type MailConfig struct {
	// SMTP settings
	SMTPHost       string
	SMTPPort       int
	SMTPUsername   string
	SMTPPassword   string
	SMTPEncryption string

	// From settings
	FromAddress string
	FromName    string
	Domain      string

	// API-based mailer settings
	API    string
	APIKey string
	APIURL string
}

// StorageConfig holds file storage settings
type StorageConfig struct {
	// S3 settings
	S3Key      string
	S3Secret   string
	S3Region   string
	S3Endpoint string
	S3Bucket   string

	// MinIO settings
	MinIOEndpoint  string
	MinIOAccessKey string
	MinIOSecret    string
	MinIORegion    string
	MinIOBucket    string
	MinIOUseSSL    bool
}

// LoggingConfig holds logging settings
type LoggingConfig struct {
	Level  string // trace, debug, info, warn, error, fatal
	Format string // json, text
}

// JobsConfig holds background job settings
type JobsConfig struct {
	Workers int
	// Deprecated: EnablePersistence holds JOB_ENABLE_PERSISTENCE, which has
	// been ignored since v0.15.0: with a database, jobs are stored in it. New
	// logs a warning when it is set. The field is removed in v0.25.0.
	EnablePersistence bool
}

// OTelConfig holds OpenTelemetry settings
type OTelConfig struct {
	Enabled        bool    // Enable OpenTelemetry tracing
	ServiceName    string  // Service name for traces
	ServiceVersion string  // Service version
	Environment    string  // Deployment environment (production, staging, etc.)
	Exporter       string  // Exporter type: otlp, none
	Endpoint       string  // Collector endpoint (e.g., localhost:4317)
	Insecure       bool    // Disable TLS for exporter connection
	Sampler        string  // Sampling strategy: always, never, ratio, parent
	SampleRatio    float64 // Sample ratio (0.0-1.0) when using ratio sampler
	EnableMetrics  bool    // Enable OpenTelemetry metrics
}

// Load reads configuration from environment variables and validates it.
// Returns an error if required values are missing or invalid.
func Load() (*Config, error) {
	return LoadFrom(os.LookupEnv)
}

// LoadFrom is Load with the variables read through lookup instead of the
// process environment, so two applications in one process (parallel tests)
// can be configured differently. lookup has the signature of os.LookupEnv.
func LoadFrom(lookup func(key string) (string, bool)) (*Config, error) {
	s := &source{lookup: lookup}
	cfg := &Config{}

	// App config
	cfg.App.Name = s.get("APP_NAME")
	cfg.App.Debug = s.bool("DEBUG", false)
	cfg.App.EncryptionKey = s.get("KEY")
	cfg.App.Renderer = s.def("RENDERER", "go")
	cfg.App.Cache = s.get("CACHE")
	cfg.App.SMSProvider = s.get("SMS_PROVIDER")

	// Server config
	cfg.Server.Port = s.int("PORT", 4000)
	cfg.Server.ServerName = s.get("SERVER_NAME")
	cfg.Server.URL = s.get("APP_URL")
	cfg.Server.Secure = s.bool("SECURE", true)

	// Database config
	cfg.Database.Type = s.get("DATABASE_TYPE")
	cfg.Database.TestDSN = s.get("TJOTEST_DSN")
	cfg.Database.Host = s.get("DATABASE_HOST")
	cfg.Database.Port = s.int("DATABASE_PORT", 5432)
	cfg.Database.User = s.get("DATABASE_USER")
	cfg.Database.Password = s.get("DATABASE_PASS")
	cfg.Database.Name = s.get("DATABASE_NAME")
	cfg.Database.SSLMode = s.def("DATABASE_SSL_MODE", "disable")
	cfg.Database.TablePrefix = s.get("DATABASE_TABLE_PREFIX")

	// Redis config
	cfg.Redis.Host = s.def("REDIS_HOST", "localhost")
	cfg.Redis.Port = s.int("REDIS_PORT", 6379)
	cfg.Redis.Password = s.get("REDIS_PASSWORD")
	cfg.Redis.Prefix = s.get("REDIS_PREFIX")

	// Session config
	cfg.Session.Type = s.def("SESSION_TYPE", "cookie")

	// Cookie config
	cfg.Cookie.Name = s.def("COOKIE_NAME", "tjo_session")
	cfg.Cookie.Lifetime = s.int("COOKIE_LIFETIME", 1440) // 24 hours default
	// COOKIE_PERSIST is the spelling the .env template and the documentation
	// teach; COOKIE_PERSISTS is what this used to read and what existing .env
	// files hold, so it stays a fallback (issue #338).
	cfg.Cookie.Persist = s.boolWithLegacy("COOKIE_PERSIST", "COOKIE_PERSISTS", true)
	// A one-time nudge for the existing .env files that still hold the old
	// spelling (issue #338): it works, but the docs teach COOKIE_PERSIST.
	if s.get("COOKIE_PERSIST") == "" && s.get("COOKIE_PERSISTS") != "" {
		log.Printf("config: COOKIE_PERSISTS is a legacy spelling of COOKIE_PERSIST; rename it in your .env")
	}
	cfg.Cookie.Secure = s.bool("COOKIE_SECURE", true)
	cfg.Cookie.Domain = s.get("COOKIE_DOMAIN")

	// Mail config
	cfg.Mail.SMTPHost = s.get("SMTP_HOST")
	cfg.Mail.SMTPPort = s.int("SMTP_PORT", 587)
	cfg.Mail.SMTPUsername = s.get("SMTP_USERNAME")
	cfg.Mail.SMTPPassword = s.get("SMTP_PASSWORD")
	cfg.Mail.SMTPEncryption = s.def("SMTP_ENCRYPTION", "tls")
	cfg.Mail.FromAddress = s.get("MAIL_FROM_ADDRESS")
	cfg.Mail.FromName = s.get("MAIL_FROM_NAME")
	cfg.Mail.Domain = s.get("MAIL_DOMAIN")
	cfg.Mail.API = s.get("MAILER_API")
	cfg.Mail.APIKey = s.get("MAILER_KEY")
	cfg.Mail.APIURL = s.get("MAILER_URL")

	// Storage config - S3
	cfg.Storage.S3Key = s.get("S3_KEY")
	cfg.Storage.S3Secret = s.get("S3_SECRET")
	cfg.Storage.S3Region = s.get("S3_REGION")
	cfg.Storage.S3Endpoint = s.get("S3_ENDPOINT")
	cfg.Storage.S3Bucket = s.get("S3_BUCKET")

	// Storage config - MinIO
	cfg.Storage.MinIOEndpoint = s.get("MINIO_ENDPOINT")
	cfg.Storage.MinIOAccessKey = s.get("MINIO_ACCESS_KEY")
	cfg.Storage.MinIOSecret = s.get("MINIO_SECRET")
	cfg.Storage.MinIORegion = s.get("MINIO_REGION")
	cfg.Storage.MinIOBucket = s.get("MINIO_BUCKET")
	cfg.Storage.MinIOUseSSL = s.bool("MINIO_USE_SSL", false)

	// Logging config
	cfg.Logging.Level = s.def("LOG_LEVEL", "info")
	cfg.Logging.Format = s.def("LOG_FORMAT", "json")

	// Jobs config
	cfg.Jobs.Workers = s.int("JOB_WORKERS", 5)
	cfg.Jobs.EnablePersistence = s.bool("JOB_ENABLE_PERSISTENCE", false)

	// OTel config
	cfg.OTel.Enabled = s.bool("OTEL_ENABLED", false)
	cfg.OTel.ServiceName = s.get("OTEL_SERVICE_NAME")
	cfg.OTel.ServiceVersion = s.get("OTEL_SERVICE_VERSION")
	cfg.OTel.Environment = s.get("OTEL_ENVIRONMENT")
	cfg.OTel.Exporter = s.def("OTEL_EXPORTER", "otlp")
	cfg.OTel.Endpoint = s.get("OTEL_ENDPOINT")
	cfg.OTel.Insecure = s.bool("OTEL_INSECURE", false)
	cfg.OTel.Sampler = s.def("OTEL_SAMPLER", "always")
	cfg.OTel.SampleRatio = s.float("OTEL_SAMPLE_RATIO", 1.0)
	// OTEL_METRICS_ENABLED is the otel module's old spelling, which its docs
	// taught. The module now takes .env settings from here, so both count.
	cfg.OTel.EnableMetrics = s.bool("OTEL_ENABLE_METRICS", false) || s.bool("OTEL_METRICS_ENABLED", false)

	cfg.parseErrors = s.errs

	// Validate
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// Validate checks that all configuration values are valid.
// Returns a combined error with all validation failures.
func (c *Config) Validate() error {
	var errs []string

	// Malformed values seen while reading the environment. Reported here so a
	// typo fails startup instead of silently becoming the default.
	errs = append(errs, c.parseErrors...)

	// Server validation
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		errs = append(errs, fmt.Sprintf("invalid PORT: %d (must be 1-65535)", c.Server.Port))
	}

	// Database validation (only if type is set)
	if c.Database.Type != "" {
		validDBTypes := map[string]bool{
			"postgres": true, "postgresql": true, "pgx": true,
			"mysql": true, "mariadb": true,
			"sqlite": true, "sqlite3": true,
		}
		if !validDBTypes[strings.ToLower(c.Database.Type)] {
			errs = append(errs, fmt.Sprintf("invalid DATABASE_TYPE: %s", c.Database.Type))
		}
	}

	// Session validation.
	//
	// This list has to match what session.InitSecureSession can actually
	// serve. "badger" used to be accepted here with no badger session store
	// existing anywhere, so it fell through to an in-memory store.
	validSessionTypes := map[string]bool{
		"cookie": true, "redis": true, "database": true,
	}
	if !validSessionTypes[c.Session.Type] {
		errs = append(errs, fmt.Sprintf("invalid SESSION_TYPE: %s", c.Session.Type))
	}

	// Redis validation (if redis session is used)
	if c.Session.Type == "redis" && c.Redis.Host == "" {
		errs = append(errs, "REDIS_HOST is required when SESSION_TYPE=redis")
	}

	// Cookie validation
	if c.Cookie.Lifetime < 0 {
		errs = append(errs, "COOKIE_LIFETIME cannot be negative")
	}

	// Logging validation
	validLogLevels := map[string]bool{
		"trace": true, "debug": true, "info": true,
		"warn": true, "error": true, "fatal": true,
	}
	if !validLogLevels[strings.ToLower(c.Logging.Level)] {
		errs = append(errs, fmt.Sprintf("invalid LOG_LEVEL: %s", c.Logging.Level))
	}

	validLogFormats := map[string]bool{"json": true, "text": true}
	if !validLogFormats[strings.ToLower(c.Logging.Format)] {
		errs = append(errs, fmt.Sprintf("invalid LOG_FORMAT: %s", c.Logging.Format))
	}

	// Jobs validation
	if c.Jobs.Workers < 1 {
		errs = append(errs, "JOB_WORKERS must be at least 1")
	}

	// OTel validation (only if enabled)
	if c.OTel.Enabled {
		if c.OTel.ServiceName == "" {
			errs = append(errs, "OTEL_SERVICE_NAME is required when OTEL_ENABLED=true")
		}

		validExporters := map[string]bool{
			"otlp": true, "none": true,
		}
		if !validExporters[strings.ToLower(c.OTel.Exporter)] {
			errs = append(errs, fmt.Sprintf("invalid OTEL_EXPORTER: %s (must be otlp or none)", c.OTel.Exporter))
		}

		if c.OTel.Exporter != "none" && c.OTel.Endpoint == "" {
			errs = append(errs, "OTEL_ENDPOINT is required when exporter is enabled")
		}

		validSamplers := map[string]bool{
			"always": true, "never": true, "ratio": true, "parent": true,
		}
		if !validSamplers[strings.ToLower(c.OTel.Sampler)] {
			errs = append(errs, fmt.Sprintf("invalid OTEL_SAMPLER: %s", c.OTel.Sampler))
		}

		if c.OTel.SampleRatio < 0 || c.OTel.SampleRatio > 1 {
			errs = append(errs, "OTEL_SAMPLE_RATIO must be between 0.0 and 1.0")
		}
	}

	if c.App.EncryptionKey != "" {
		keyLen := len(c.App.EncryptionKey)
		if keyLen != 16 && keyLen != 24 && keyLen != 32 {
			errs = append(errs, fmt.Sprintf(
				"KEY must be 16, 24, or 32 characters for AES encryption (got %d). "+
					"Use 'tjo make key' to generate a valid key", keyLen))
		}
	}

	if len(errs) > 0 {
		return errors.New("configuration errors: " + strings.Join(errs, "; "))
	}

	return nil
}

// RequireEncryptionKey refuses an empty KEY unless DEBUG=true.
//
// Validate used to check the key's length only when one was set, so an empty
// key passed, and urlsigner signed activation and password-reset links with an
// empty secret: anyone could forge them (issue #93). This is separate from
// Validate because the tjo CLI loads the same configuration, and `tjo make key`
// has to work in exactly the project that has no key yet. tjo.New calls it
// before serving anything.
func (c *Config) RequireEncryptionKey() error {
	if c.App.EncryptionKey == "" && !c.App.Debug {
		return errors.New("KEY is required unless DEBUG=true: without it signed links " +
			"(account activation, password reset) are forgeable. Use 'tjo make key' to generate one")
	}
	return nil
}

// Helper functions

// source reads configuration variables and collects malformed values so
// Validate can report them. A default is the right answer for an *unset*
// variable, not for an invalid one: PORT=80O0 used to bind 4000 in silence,
// and Validate never saw the typo because the bad value had already been
// replaced by a good one.
type source struct {
	lookup func(string) (string, bool)
	errs   []string
}

func (s *source) get(key string) string {
	v, _ := s.lookup(key)
	return v
}

func (s *source) def(key, defaultVal string) string {
	if val := s.get(key); val != "" {
		return val
	}
	return defaultVal
}

func (s *source) bad(key, val, want string) {
	s.errs = append(s.errs, fmt.Sprintf("%s=%q is not a valid %s", key, val, want))
}

func (s *source) bool(key string, defaultVal bool) bool {
	val := s.get(key)
	if val == "" {
		return defaultVal
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		s.bad(key, val, "boolean")
		return defaultVal
	}
	return b
}

// boolWithLegacy reads key, or legacyKey when key is unset: legacyKey is an
// old spelling that existing .env files still hold and must keep working.
func (s *source) boolWithLegacy(key, legacyKey string, defaultVal bool) bool {
	if val := s.get(key); val != "" {
		return s.bool(key, defaultVal)
	}
	return s.bool(legacyKey, defaultVal)
}

func (s *source) int(key string, defaultVal int) int {
	val := s.get(key)
	if val == "" {
		return defaultVal
	}
	i, err := strconv.Atoi(val)
	if err != nil {
		s.bad(key, val, "integer")
		return defaultVal
	}
	return i
}

func (s *source) float(key string, defaultVal float64) float64 {
	val := s.get(key)
	if val == "" {
		return defaultVal
	}
	f, err := strconv.ParseFloat(val, 64)
	if err != nil {
		s.bad(key, val, "number")
		return defaultVal
	}
	return f
}

// DSN returns the database connection string for the configured database type.
// When TestDSN is set (internally by tjotest via TJOTEST_DSN in app.Env), it
// is returned verbatim so TLS settings, query parameters, and special password
// characters are never lost (#401).
func (c *DatabaseConfig) DSN(rootPath string) string {
	if c.TestDSN != "" {
		return c.TestDSN
	}
	switch strings.ToLower(c.Type) {
	case "postgres", "postgresql", "pgx":
		dsn := fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=%s timezone=UTC connect_timeout=5",
			c.Host, c.Port, c.User, c.Name, c.SSLMode)
		if c.Password != "" {
			dsn = fmt.Sprintf("%s password=%s", dsn, c.Password)
		}
		return dsn

	case "mysql", "mariadb":
		return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?collation=utf8mb4_unicode_ci&parseTime=true&loc=UTC&timeout=5s",
			c.User, c.Password, c.Host, c.Port, c.Name)

	case "sqlite", "sqlite3":
		if !strings.HasPrefix(c.Name, "/") && !strings.Contains(c.Name, ":") {
			return fmt.Sprintf("%s/data/%s", rootPath, c.Name)
		}
		return c.Name

	default:
		return ""
	}
}

// IsEnabled returns true if a database is configured
func (c *DatabaseConfig) IsEnabled() bool {
	return c.Type != ""
}

// IsS3Enabled returns true if S3 storage is configured
func (c *StorageConfig) IsS3Enabled() bool {
	return c.S3Bucket != ""
}

// IsMinIOEnabled returns true if MinIO storage is configured
func (c *StorageConfig) IsMinIOEnabled() bool {
	return c.MinIOSecret != ""
}

// IsEnabled returns true if OpenTelemetry is configured and enabled
func (c *OTelConfig) IsEnabled() bool {
	return c.Enabled && c.ServiceName != ""
}
