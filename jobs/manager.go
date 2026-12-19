package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

type JobManager struct {
	queueManager *QueueManager
	workflows    map[string]bool
	processor    *JobProcessor
	workerPool   *WorkerPool
	scheduler    *cron.Cron
	persistence  *JobPersistence
	config       *ManagerConfig
	ctx          context.Context
	cancel       context.CancelFunc
	mutex        sync.RWMutex
	running      bool
}

type ManagerConfig struct {
	DefaultQueue   string
	DefaultWorkers int

	// NewQueue builds the queue behind a name the first time it is used. Nil
	// means MemoryQueue. tjo.New sets it to an SQLQueue when a database is
	// configured, which is what makes queued jobs survive a restart and lets
	// workflows park.
	NewQueue func(name string) Queue

	// Deprecated: EnablePersistence copies an in-memory queue to a table every
	// PersistenceInterval and never reads it back. With a database configured,
	// tjo.New uses SQLQueue, where the table is the queue.
	EnablePersistence     bool
	PersistenceInterval   time.Duration
	SchedulerPollInterval time.Duration
	RetryConfig           RetryConfig
	MaxQueueSize          int
}

type JobPersistence struct {
	db       *sql.DB
	interval time.Duration
	mutex    sync.RWMutex
}

func DefaultManagerConfig() *ManagerConfig {
	return &ManagerConfig{
		DefaultQueue:          "default",
		DefaultWorkers:        5,
		EnablePersistence:     false,
		PersistenceInterval:   time.Minute * 5,
		SchedulerPollInterval: time.Second * 30,
		RetryConfig:           DefaultRetryConfig(),
		MaxQueueSize:          1000,
	}
}

func NewJobManager(config *ManagerConfig) *JobManager {
	if config == nil {
		config = DefaultManagerConfig()
	}

	ctx, cancel := context.WithCancel(context.Background())

	queueManager := NewQueueManager()
	if config.NewQueue != nil {
		queueManager.newQueue = config.NewQueue
	}
	processor := NewJobProcessor(config.RetryConfig)
	workerPool := NewWorkerPool(processor)

	scheduler := cron.New(cron.WithSeconds())

	jm := &JobManager{
		queueManager: queueManager,
		workflows:    make(map[string]bool),
		processor:    processor,
		workerPool:   workerPool,
		scheduler:    scheduler,
		config:       config,
		ctx:          ctx,
		cancel:       cancel,
	}

	// Workers start in Start, not here. On a durable queue a worker started
	// now would claim jobs left from the last run before the application had
	// registered their handlers, and fail them as unhandled.

	// A queue that settles keeps a failed job's row at status failed, which is
	// its dead letter. Only a queue that forgets a popped job needs a second
	// queue to remember failures in.
	if _, durable := queueManager.GetOrCreateQueue(config.DefaultQueue).(Settler); !durable {
		processor.SetDeadLetterQueue(queueManager.GetOrCreateQueue("dead_letter"))
	}

	return jm
}

// startDefaultWorkers staffs the default queue. Called from Start, the first
// time and again when a previous Stop emptied the pool.
func (jm *JobManager) startDefaultWorkers() {
	defaultQueue := jm.queueManager.GetOrCreateQueue(jm.config.DefaultQueue)
	for i := 0; i < jm.config.DefaultWorkers; i++ {
		jm.workerPool.AddWorker(jm.config.DefaultQueue, defaultQueue)
	}
}

func (jm *JobManager) Start() error {
	jm.mutex.Lock()
	defer jm.mutex.Unlock()

	if jm.running {
		return fmt.Errorf("job manager is already running")
	}

	// Rebuild the context. Stop cancels the one built in NewJobManager and
	// nothing recreated it, so a Stop/Start cycle spawned goroutines that
	// returned immediately on the already-cancelled context while running was
	// set to true -- a manager that reported healthy and scheduled nothing.
	jm.ctx, jm.cancel = context.WithCancel(context.Background())

	// Stop drains the worker pool, so a restart needs its workers back.
	if jm.workerPool.GetActiveWorkers() == 0 {
		jm.startDefaultWorkers()
	}

	jm.scheduler.Start()

	if jm.config.EnablePersistence && jm.persistence != nil {
		go jm.runPersistence(jm.ctx)
	}

	go jm.runScheduledJobProcessor(jm.ctx)

	jm.running = true
	slog.Info("jobs: manager started")
	return nil
}

// Stop is Shutdown with ten seconds for the jobs in flight.
func (jm *JobManager) Stop() error {
	return jm.Shutdown(context.Background())
}

// Shutdown stops the manager. Workers take no more jobs; the jobs they are
// running get until ctx is done to finish, and what is still running then goes
// back to its queue without the attempt being counted, where the queue can do
// that (SQLQueue can). A ctx with no deadline gets ten seconds, so that one
// stuck handler cannot hold a shutdown up for ever.
func (jm *JobManager) Shutdown(ctx context.Context) error {
	jm.mutex.Lock()
	// Nothing to stop is not an error. Every application that is built and
	// shut down without serving (a test, a migrate-and-exit command) has a
	// manager that was never started, and Tjo.Shutdown used to report "job
	// manager is not running" for each of them. A second Shutdown is the same
	// case. Workers that are somehow running without Start are still stopped.
	if !jm.running && jm.workerPool.GetActiveWorkers() == 0 {
		jm.mutex.Unlock()
		return nil
	}
	jm.running = false
	jm.cancel()

	// Unlocked before the wait, not after it. The jobs being waited for are
	// still running, and a handler that enqueues its follow-up job takes this
	// lock in Enqueue: held across the wait, it stopped every such handler
	// until the deadline, which then gave up on a job that had only been
	// waiting for the shutdown to let go.
	jm.mutex.Unlock()

	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, workerStopTimeout)
		defer cancel()
	}

	jm.scheduler.Stop()
	jm.workerPool.Shutdown(ctx)

	if jm.persistence != nil {
		jm.savePersistentJobs()
	}

	slog.Info("jobs: manager stopped")
	return nil
}

// Deprecated: SetPersistence periodically copies in-memory jobs to a table and
// never restores them. Give ManagerConfig.NewQueue an SQLQueue instead, as
// tjo.New does when a database is configured.
func (jm *JobManager) SetPersistence(db *sql.DB) error {
	jm.persistence = &JobPersistence{
		db:       db,
		interval: jm.config.PersistenceInterval,
	}

	return jm.initializePersistenceSchema()
}

func (jm *JobManager) initializePersistenceSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS background_jobs (
		id TEXT PRIMARY KEY,
		type TEXT NOT NULL,
		queue TEXT NOT NULL,
		priority INTEGER NOT NULL,
		payload TEXT NOT NULL,
		status TEXT NOT NULL,
		attempts INTEGER NOT NULL,
		max_attempts INTEGER NOT NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		scheduled_at DATETIME,
		started_at DATETIME,
		completed_at DATETIME,
		failed_at DATETIME,
		error TEXT,
		result TEXT,
		metadata TEXT
	);
	
	CREATE INDEX IF NOT EXISTS idx_jobs_status ON background_jobs(status);
	CREATE INDEX IF NOT EXISTS idx_jobs_queue ON background_jobs(queue);
	CREATE INDEX IF NOT EXISTS idx_jobs_scheduled ON background_jobs(scheduled_at);
	`

	_, err := jm.persistence.db.Exec(schema)
	return err
}

func (jm *JobManager) Enqueue(job *Job) error {
	if job.Queue == "" {
		job.Queue = jm.config.DefaultQueue
	}

	queue := jm.queueManager.GetOrCreateQueue(job.Queue)

	if jm.isWorkflow(job.Type) {
		if _, ok := queue.(Parker); !ok {
			return fmt.Errorf("%w: workflow %q on queue %q", ErrCannotPark, job.Type, job.Queue)
		}
	}

	if jm.config.MaxQueueSize > 0 && queue.Size() >= jm.config.MaxQueueSize {
		return fmt.Errorf("queue %s is full (max size: %d)", job.Queue, jm.config.MaxQueueSize)
	}

	if err := queue.Push(job); err != nil {
		return err
	}

	jm.processor.emitEvent(EventJobQueued, job, nil, nil)

	if jm.persistence != nil {
		jm.saveJobToDB(job)
	}

	return nil
}

// ErrTxNotSupported is returned by EnqueueTx when the target queue cannot
// enqueue inside a caller's SQL transaction (for example MemoryQueue).
var ErrTxNotSupported = errors.New("jobs: queue does not support transactional enqueue; configure a database-backed SQLQueue")

// EnqueueTx inserts job into tjo_jobs inside the caller's SQL transaction tx
// (the outbox pattern, with no separate outbox table). If tx rolls back, the
// job never runs; if tx commits, the job becomes visible to workers atomically
// with the business data written in tx.
//
// Returns ErrTxNotSupported if the target queue does not implement TxEnqueuer.
func (jm *JobManager) EnqueueTx(ctx context.Context, tx *sql.Tx, job *Job) error {
	if tx == nil {
		return errors.New("jobs: EnqueueTx requires a non-nil transaction")
	}
	if job == nil {
		return errors.New("jobs: EnqueueTx requires a non-nil job")
	}
	if job.Queue == "" {
		job.Queue = jm.config.DefaultQueue
	}

	queue := jm.queueManager.GetOrCreateQueue(job.Queue)

	if jm.isWorkflow(job.Type) {
		if _, ok := queue.(Parker); !ok {
			return fmt.Errorf("%w: workflow %q on queue %q", ErrCannotPark, job.Type, job.Queue)
		}
	}

	txq, ok := queue.(TxEnqueuer)
	if !ok {
		return fmt.Errorf("%w (queue %q)", ErrTxNotSupported, job.Queue)
	}

	return txq.PushTx(ctx, tx, job)
}

func (jm *JobManager) EnqueueIn(job *Job, delay time.Duration) error {
	scheduledAt := time.Now().Add(delay)
	job.WithScheduledAt(scheduledAt)
	return jm.Enqueue(job)
}

func (jm *JobManager) EnqueueAt(job *Job, at time.Time) error {
	job.WithScheduledAt(at)
	return jm.Enqueue(job)
}

// ScheduleCron enqueues a job of jobType on queue, with payload, at every tick
// of cronExpr: six fields, seconds first, in the server's local time. It is a
// cron inside this JobManager with no lock and no unique key, so with a queue
// that several instances share, every instance enqueues the job on every
// tick, and three instances run a nightly job three times.
//
// Deprecated: use app.Schedule.Dispatch with scheduler.OnOneInstance(), which
// enqueues one job per tick across instances, in UTC, and shows each run in
// /admin/ops (docs/scheduling.md). OnOneInstance needs a shared cache
// (CACHE=database or CACHE=redis), and Dispatch returns
// scheduler.ErrNoLocker without one, so check its error. Its expressions have
// five fields, so drop the seconds:
//
//	if err := app.Schedule.Dispatch("cleanup", "0 0 * * *", func() *jobs.Job {
//		return jobs.NewJob("cleanup", "maintenance", payload)
//	}, scheduler.OnOneInstance()); err != nil {
//		return err
//	}
func (jm *JobManager) ScheduleCron(cronExpr string, jobType string, queue string, payload map[string]interface{}) (cron.EntryID, error) {
	return jm.scheduler.AddFunc(cronExpr, func() {
		job := NewJob(jobType, queue, payload)
		if err := jm.Enqueue(job); err != nil {
			slog.Error("jobs: could not enqueue scheduled job", "error", err)
		}
	})
}

// UnscheduleCron removes an entry that ScheduleCron added.
//
// Deprecated: ScheduleCron is deprecated for app.Schedule with
// scheduler.OnOneInstance(); a task there is removed with app.Schedule.Remove.
func (jm *JobManager) UnscheduleCron(entryID cron.EntryID) {
	jm.scheduler.Remove(entryID)
}

func (jm *JobManager) RegisterHandler(jobType string, handler JobHandler) {
	jm.processor.RegisterHandler(jobType, handler)
}

// ErrCannotPark is returned when a workflow is enqueued on a queue that cannot
// suspend a job. On such a queue the workflow would run to its first Sleep or
// WaitForEvent and be lost there, because the job was removed when it was
// popped and there is no row to reschedule.
var ErrCannotPark = errors.New("jobs: queue cannot park jobs, so a workflow on it would be lost at its first Sleep")

// RegisterWorkflow registers a handler that uses Workflows: Step, Sleep or
// WaitForEvent. It is RegisterHandler plus a promise Enqueue keeps: a job of
// this type is refused by a queue that cannot park, instead of being lost at
// its first Sleep.
func (jm *JobManager) RegisterWorkflow(jobType string, handler JobHandlerFunc) error {
	if jobType == "" {
		return errors.New("jobs: workflow type is empty")
	}

	jm.mutex.Lock()
	jm.workflows[jobType] = true
	jm.mutex.Unlock()

	jm.processor.RegisterHandler(jobType, handler)
	return nil
}

func (jm *JobManager) isWorkflow(jobType string) bool {
	jm.mutex.RLock()
	defer jm.mutex.RUnlock()
	return jm.workflows[jobType]
}

func (jm *JobManager) RegisterHandlerFunc(jobType string, handler JobHandlerFunc) {
	jm.processor.RegisterHandlerFunc(jobType, handler)
}

func (jm *JobManager) AddEventListener(listener EventListener) {
	jm.processor.AddEventListener(listener)
}

func (jm *JobManager) AddEventListenerFunc(listener EventListenerFunc) {
	jm.processor.AddEventListenerFunc(listener)
}

func (jm *JobManager) ScaleQueue(queueName string, workerCount int) error {
	queue := jm.queueManager.GetOrCreateQueue(queueName)
	return jm.workerPool.ScaleQueue(queueName, queue, workerCount)
}

func (jm *JobManager) GetQueueStats() map[string]QueueStats {
	return jm.queueManager.GetQueueStats()
}

func (jm *JobManager) GetWorkerStats() []WorkerStats {
	return jm.workerPool.GetAllWorkerStats()
}

func (jm *JobManager) GetProcessorMetrics() ProcessorMetrics {
	return jm.processor.GetMetrics()
}

func (jm *JobManager) GetManagerStats() ManagerStats {
	queueStats := jm.GetQueueStats()
	workerStats := jm.GetWorkerStats()
	metrics := jm.GetProcessorMetrics()

	totalJobs := 0
	for _, stats := range queueStats {
		totalJobs += stats.Size
	}

	return ManagerStats{
		TotalQueues:      len(queueStats),
		TotalWorkers:     len(workerStats),
		ActiveWorkers:    jm.workerPool.GetActiveWorkers(),
		BusyWorkers:      jm.workerPool.GetBusyWorkers(),
		TotalJobs:        totalJobs,
		QueueStats:       queueStats,
		WorkerStats:      workerStats,
		ProcessorMetrics: metrics,
		IsRunning:        jm.running,
	}
}

func (jm *JobManager) ClearQueue(queueName string) error {
	return jm.queueManager.ClearQueue(queueName)
}

func (jm *JobManager) PauseQueue(queueName string) error {
	return jm.workerPool.ScaleQueue(queueName, jm.queueManager.GetOrCreateQueue(queueName), 0)
}

func (jm *JobManager) ResumeQueue(queueName string, workerCount int) error {
	if workerCount == 0 {
		workerCount = jm.config.DefaultWorkers
	}
	return jm.ScaleQueue(queueName, workerCount)
}

// runScheduledJobProcessor takes ctx as a parameter rather than reading
// jm.ctx: Start reassigns that field on restart, which raced with the
// goroutines a previous Start had left reading it.
func (jm *JobManager) runScheduledJobProcessor(ctx context.Context) {
	ticker := time.NewTicker(jm.config.SchedulerPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			jm.processScheduledJobs()
		}
	}
}

func (jm *JobManager) processScheduledJobs() {
	for _, queueName := range jm.queueManager.ListQueues() {
		queue, err := jm.queueManager.GetQueue(queueName)
		if err != nil {
			continue
		}

		if memQueue, ok := queue.(*MemoryQueue); ok {
			memQueue.PromoteScheduled()
		}
	}
}

// runPersistence takes ctx for the same reason as runScheduledJobProcessor.
func (jm *JobManager) runPersistence(ctx context.Context) {
	ticker := time.NewTicker(jm.persistence.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			jm.savePersistentJobs()
		}
	}
}

func (jm *JobManager) savePersistentJobs() {
	if jm.persistence == nil {
		return
	}

	for _, queueName := range jm.queueManager.ListQueues() {
		queue, err := jm.queueManager.GetQueue(queueName)
		if err != nil {
			continue
		}

		if memQueue, ok := queue.(*MemoryQueue); ok {
			jobs := memQueue.GetJobs()
			for _, job := range jobs {
				jm.saveJobToDB(job)
			}
		}
	}
}

func (jm *JobManager) saveJobToDB(job *Job) {
	if jm.persistence == nil {
		return
	}

	payloadJSON, _ := jsonMarshal(job.Payload)
	metadataJSON, _ := jsonMarshal(job.Metadata)
	resultJSON, _ := jsonMarshal(job.Result)

	query := `
		INSERT OR REPLACE INTO background_jobs (
			id, type, queue, priority, payload, status, attempts, max_attempts,
			created_at, updated_at, scheduled_at, started_at, completed_at, failed_at,
			error, result, metadata
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`

	_, err := jm.persistence.db.Exec(query,
		job.ID, job.Type, job.Queue, job.Priority, string(payloadJSON), job.Status,
		job.Attempts, job.MaxAttempts, job.CreatedAt, job.UpdatedAt,
		job.ScheduledAt, job.StartedAt, job.CompletedAt, job.FailedAt,
		job.Error, string(resultJSON), string(metadataJSON),
	)

	if err != nil {
		slog.Error("jobs: could not save job to the database", "error", err)
	}
}

type ManagerStats struct {
	TotalQueues      int                   `json:"total_queues"`
	TotalWorkers     int                   `json:"total_workers"`
	ActiveWorkers    int                   `json:"active_workers"`
	BusyWorkers      int                   `json:"busy_workers"`
	TotalJobs        int                   `json:"total_jobs"`
	QueueStats       map[string]QueueStats `json:"queue_stats"`
	WorkerStats      []WorkerStats         `json:"worker_stats"`
	ProcessorMetrics ProcessorMetrics      `json:"processor_metrics"`
	IsRunning        bool                  `json:"is_running"`
}
