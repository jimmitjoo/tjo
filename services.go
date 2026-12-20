package tjo

import (
	"database/sql"
	"fmt"
	"log"
	"regexp"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/gomodule/redigo/redis"
	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/logging"
	"github.com/jimmitjoo/tjo/render"
	"github.com/jimmitjoo/tjo/scheduler"
	"github.com/jimmitjoo/tjo/security"
	"github.com/robfig/cron/v3"
)

// LoggingService handles all logging, metrics, and health monitoring
type LoggingService struct {
	// Deprecated: use Logger. Kept so code generated before v0.16.0 compiles;
	// both write through Logger.
	Error *log.Logger
	// Deprecated: use Logger. Kept so code generated before v0.16.0 compiles;
	// both write through Logger.
	Info *log.Logger

	Logger  *logging.Logger
	Metrics *logging.MetricRegistry
	Health  *logging.HealthMonitor
	App     *logging.ApplicationMetrics
	Tracer  Tracer // set by a tracing module such as otel
}

// ErrorLog returns a *log.Logger that routes lines through Logger at ErrorLevel,
// for APIs such as http.Server.ErrorLog. Returns nil when Logger is nil.
func (s *LoggingService) ErrorLog() *log.Logger {
	if s == nil || s.Logger == nil {
		return nil
	}
	return s.Logger.StdLogger(logging.ErrorLevel)
}

// HTTPService handles HTTP routing, sessions, and rendering
type HTTPService struct {
	Router  *chi.Mux
	Session *scs.SessionManager
	Render  *render.Render

	// Security is the header and CORS policy the router applies to every
	// response. New fills it from DEBUG and CORS_ALLOWED_ORIGINS; change its
	// fields before the server starts. It is read once, at the first request.
	Security security.SecurityConfig

	securityDisabled bool
}

// DisableSecurityMiddleware takes the security headers and CORS off the
// router. They used to be one line in the skeleton's routes.go, which made
// leaving them out the default for anything not built from the skeleton
// (issue #93). Turning them off is now this call, so it cannot happen by
// omission. Call it before the server starts.
func (h *HTTPService) DisableSecurityMiddleware() {
	h.securityDisabled = true
}

// DataService handles database, caching, and file storage
type DataService struct {
	DB         Database
	Cache      cache.Cache
	Files      *FileSystemRegistry
	redisCache *cache.RedisCache
	redisPool  *redis.Pool
	sqlCache   *cache.SQLCache
}

// NewDataService creates a new data service
func NewDataService() *DataService {
	return &DataService{
		Files: NewFileSystemRegistry(),
	}
}

// BackgroundService handles background jobs, scheduling, mail, and SMS
type BackgroundService struct {
	Jobs *jobs.JobManager

	// Queue is the default job queue when a database is configured, and nil
	// otherwise. Enqueue through Jobs; use Queue for PushTx, which enqueues in
	// the caller's transaction, and to hand the queue to the ops dashboard.
	Queue *jobs.SQLQueue

	// Workflows stores the checkpoints of durable workflows, in the same
	// database. Nil without one, because workflows need a queue that can park.
	Workflows *jobs.Workflows

	// Batches tracks job batches (progress and Then/Catch/Finally callbacks)
	// in the same database as Queue. Nil without a database.
	Batches *jobs.Batches

	Scheduler *cron.Cron
	// Mail and SMS send through the module that provides them. Without one
	// they return ErrNoMailer and ErrNoSMSSender.
	Mail        Mailer
	SMS         SMSSender
	schedule    *scheduler.Scheduler
	cronEntries map[string]cron.EntryID
	cronRuns    map[string]*CronRun
	cronMu      sync.RWMutex
}

// CronRun is what happened the last time a scheduled job ran.
//
// Nothing recorded this before, which is why a cron entry that had silently
// stopped firing was invisible: the scheduler knew the job existed and nothing
// knew whether it had ever done anything.
type CronRun struct {
	// Name is the scheduled job.
	Name string

	// Schedule is the cron expression or descriptor (e.g. "0 2 * * *", "@hourly").
	Schedule string

	// LastRun is when it last started. Zero means it has not run since the
	// process started -- which for a nightly job is normal for most of the day,
	// and is why the dashboard shows the schedule next to it.
	LastRun time.Time

	// NextRun is when the task is next scheduled to fire.
	NextRun time.Time

	// Duration is how long the last run took.
	Duration time.Duration

	// Runs and Failures count since the process started (or across instances
	// when backed by a shared cache store).
	Runs     int
	Failures int

	// LastError is the error or recovered panic from the last failed run.
	LastError string
}

// ScheduleCron adds a named cron job that can be unscheduled later.
// Returns the entry ID and any error from adding the job.
//
// fn runs inside this process, in the server's local time, with no lock: with
// several instances, every instance runs it on every tick.
//
// Deprecated: use app.Schedule.Add, which takes the same five-field
// expression and runs it in UTC. Pass scheduler.OnOneInstance() to run a tick
// once across instances; that needs a shared cache (CACHE=database or
// CACHE=redis), and without one Add returns scheduler.ErrNoLocker.
func (b *BackgroundService) ScheduleCron(name, expr string, fn func()) (cron.EntryID, error) {
	b.cronMu.Lock()
	defer b.cronMu.Unlock()

	if b.cronEntries == nil {
		b.cronEntries = make(map[string]cron.EntryID)
	}
	if b.cronRuns == nil {
		b.cronRuns = make(map[string]*CronRun)
	}

	// Wrapped so that the run is recorded and a panic in a scheduled job is
	// contained. robfig/cron's default logger prints a recovered panic and
	// keeps the entry, but nothing else could tell that it had happened; a job
	// panicking every night looked exactly like a job doing its work.
	id, err := b.Scheduler.AddFunc(expr, func() { b.runCron(name, fn) })
	if err != nil {
		return 0, err
	}

	b.cronEntries[name] = id
	b.cronRuns[name] = &CronRun{Name: name, Schedule: expr}
	return id, nil
}

// runCron records one run.
func (b *BackgroundService) runCron(name string, fn func()) {
	started := time.Now()

	defer func() {
		recovered := recover()

		b.cronMu.Lock()
		defer b.cronMu.Unlock()

		run := b.cronRuns[name]
		if run == nil {
			run = &CronRun{Name: name}
			b.cronRuns[name] = run
		}

		run.LastRun = started
		run.Duration = time.Since(started)
		run.Runs++

		if recovered != nil {
			run.Failures++
			run.LastError = fmt.Sprint(recovered)
		}
	}()

	fn()
}

// CronStatus reports the schedule, last run and next run of every scheduled
// task (both app.Schedule tasks and legacy ScheduleCron jobs), sorted by name.
func (b *BackgroundService) CronStatus() []CronRun {
	b.cronMu.RLock()
	out := make([]CronRun, 0, len(b.cronRuns))
	for name, run := range b.cronRuns {
		cr := *run
		if b.Scheduler != nil {
			if id, ok := b.cronEntries[name]; ok {
				if entry := b.Scheduler.Entry(id); entry.ID != 0 {
					cr.NextRun = entry.Next
				}
			}
		}
		out = append(out, cr)
	}
	sched := b.schedule
	b.cronMu.RUnlock()

	if sched != nil {
		for _, st := range sched.Status() {
			out = append(out, CronRun{
				Name:      st.Name,
				Schedule:  st.Schedule,
				LastRun:   st.LastRun,
				NextRun:   st.NextRun,
				Duration:  st.Duration,
				Runs:      st.Runs,
				Failures:  st.Failures,
				LastError: st.LastError,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// UnscheduleCron removes a named cron job. Returns true if the job was found and removed.
//
// Deprecated: use app.Schedule.Remove, for a task added with
// app.Schedule.Add.
func (b *BackgroundService) UnscheduleCron(name string) bool {
	b.cronMu.Lock()
	defer b.cronMu.Unlock()

	if id, ok := b.cronEntries[name]; ok {
		b.Scheduler.Remove(id)
		delete(b.cronEntries, name)
		delete(b.cronRuns, name)
		return true
	}
	return false
}

// GetCronEntry returns the entry ID for a named cron job.
func (b *BackgroundService) GetCronEntry(name string) (cron.EntryID, bool) {
	b.cronMu.RLock()
	defer b.cronMu.RUnlock()

	id, ok := b.cronEntries[name]
	return id, ok
}

// ListCronJobs returns all named cron job names.
func (b *BackgroundService) ListCronJobs() []string {
	b.cronMu.RLock()
	defer b.cronMu.RUnlock()

	names := make([]string, 0, len(b.cronEntries))
	for name := range b.cronEntries {
		names = append(names, name)
	}
	return names
}

// FileSystemRegistry provides thread-safe access to registered file systems.
// It uses the filesystems.FS interface for type safety instead of map[string]interface{}.
type FileSystemRegistry struct {
	systems map[string]filesystems.FS
	mu      sync.RWMutex
}

// NewFileSystemRegistry creates a new file system registry
func NewFileSystemRegistry() *FileSystemRegistry {
	return &FileSystemRegistry{
		systems: make(map[string]filesystems.FS),
	}
}

// Register adds a file system to the registry
func (r *FileSystemRegistry) Register(name string, fs filesystems.FS) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.systems[name] = fs
}

// Get retrieves a file system by name
func (r *FileSystemRegistry) Get(name string) (filesystems.FS, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fs, ok := r.systems[name]
	return fs, ok
}

// Has checks if a file system is registered
func (r *FileSystemRegistry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.systems[name]
	return ok
}

// Names returns all registered file system names
func (r *FileSystemRegistry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.systems))
	for name := range r.systems {
		names = append(names, name)
	}
	return names
}

// Database represents a database connection with metadata
type Database struct {
	DataType    string
	Pool        *sql.DB
	TablePrefix string
}

var loadTimeFuncRe = regexp.MustCompile(`\.(.*)$`)

// LoadTime logs how long the calling function has taken since start.
func (g *Tjo) LoadTime(start time.Time) {
	elapsed := time.Since(start)

	pc, _, _, _ := runtime.Caller(1)
	funcObj := runtime.FuncForPC(pc)
	funcName := loadTimeFuncRe.ReplaceAllString(funcObj.Name(), "$1")

	if g.Logging != nil && g.Logging.Logger != nil {
		g.Logging.Logger.Info("load time", map[string]interface{}{
			"func":     funcName,
			"duration": elapsed.String(),
		})
	}
}
