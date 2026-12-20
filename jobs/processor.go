package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/tenant"
)

type JobProcessor struct {
	handlers        map[string]JobHandler
	eventListeners  []EventListener
	retryConfig     RetryConfig
	deadLetterQueue Queue
	mutex           sync.RWMutex
	metrics         *ProcessorMetrics
	metricsMu       sync.RWMutex
	dispatchMu      sync.Mutex
}

type RetryConfig struct {
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	MaxAttempts   int
	BackoffFactor float64
	EnableJitter  bool
}

type EventListener interface {
	OnEvent(event *JobEvent)
}

type EventListenerFunc func(event *JobEvent)

func (f EventListenerFunc) OnEvent(event *JobEvent) {
	f(event)
}

// ProcessorMetrics is a plain value type on purpose: GetMetrics and
// ManagerStats hand copies of it to callers, and a struct carrying a
// sync.RWMutex cannot be copied safely. The lock guarding it lives on
// JobProcessor as metricsMu.
type ProcessorMetrics struct {
	JobsProcessed   int64
	JobsCompleted   int64
	JobsFailed      int64
	JobsRetried     int64
	TotalDuration   time.Duration
	AverageDuration time.Duration
}

func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		BaseDelay:     time.Second * 5,
		MaxDelay:      time.Hour,
		MaxAttempts:   3,
		BackoffFactor: 2.0,
		EnableJitter:  true,
	}
}

func NewJobProcessor(retryConfig RetryConfig) *JobProcessor {
	return &JobProcessor{
		handlers:       make(map[string]JobHandler),
		eventListeners: make([]EventListener, 0),
		retryConfig:    retryConfig,
		metrics:        &ProcessorMetrics{},
	}
}

func (jp *JobProcessor) RegisterHandler(jobType string, handler JobHandler) {
	jp.mutex.Lock()
	defer jp.mutex.Unlock()
	jp.handlers[jobType] = handler
}

func (jp *JobProcessor) RegisterHandlerFunc(jobType string, handler JobHandlerFunc) {
	jp.RegisterHandler(jobType, handler)
}

func (jp *JobProcessor) UnregisterHandler(jobType string) {
	jp.mutex.Lock()
	defer jp.mutex.Unlock()
	delete(jp.handlers, jobType)
}

func (jp *JobProcessor) AddEventListener(listener EventListener) {
	jp.mutex.Lock()
	defer jp.mutex.Unlock()
	jp.eventListeners = append(jp.eventListeners, listener)
}

func (jp *JobProcessor) AddEventListenerFunc(listener EventListenerFunc) {
	jp.AddEventListener(listener)
}

func (jp *JobProcessor) SetDeadLetterQueue(queue Queue) {
	jp.mutex.Lock()
	defer jp.mutex.Unlock()
	jp.deadLetterQueue = queue
}

func (jp *JobProcessor) ProcessJob(ctx context.Context, job *Job) error {
	startTime := time.Now()

	jp.emitEvent(EventJobStarted, job, nil, nil)
	jp.incrementProcessed()

	job.MarkRunning()

	err := jp.executeJob(ctx, job)

	duration := time.Since(startTime)
	jp.updateDuration(duration)

	if err != nil {
		// A parked workflow has not failed. Running it through the failure
		// path would spend an attempt and, worse, return nil once a retry was
		// scheduled -- which the worker would read as success and mark the job
		// completed, losing the workflow at whatever step it had reached.
		if parked, ok := IsParked(err); ok {
			job.Status = JobStatusScheduled
			job.ScheduledAt = &parked.Until
			jp.emitEvent(EventJobParked, job, err, map[string]interface{}{
				"until": parked.Until,
				"why":   parked.Why,
			})
			return err
		}

		if job.Status != JobStatusFailed {
			return jp.handleJobFailure(job, err)
		}
		return err
	}

	job.MarkCompleted(nil)
	jp.emitEvent(EventJobCompleted, job, nil, nil)
	jp.incrementCompleted()

	return nil
}

func (jp *JobProcessor) executeJob(ctx context.Context, job *Job) (err error) {
	// A panic in a handler is a failed attempt, not the end of the process.
	// Nothing recovered here, so one job that panicked took down the web
	// server with it; its row was left claimed, was claimed again when the
	// lock went stale, and the process restarted into the same panic.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("jobs: job panicked", "job", job.ID, "type", job.Type, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", r)
		}
	}()

	jp.mutex.RLock()
	handler, exists := jp.handlers[job.Type]
	jp.mutex.RUnlock()

	if !exists {
		job.MarkFailed(fmt.Errorf("no handler registered for job type: %s", job.Type))
		return fmt.Errorf("no handler registered for job type: %s", job.Type)
	}

	timeout := 30 * time.Minute
	if timeoutValue, exists := job.GetPayloadValue("timeout"); exists {
		if timeoutStr, ok := timeoutValue.(string); ok {
			if parsedTimeout, err := time.ParseDuration(timeoutStr); err == nil {
				timeout = parsedTimeout
			}
		}
	}

	// The job's tenant, and only it: a job without one runs with none,
	// whatever the worker's own context says (#171).
	jobCtx, cancel := context.WithTimeout(tenant.With(ctx, job.Tenant), timeout)
	defer cancel()

	return handler.Handle(jobCtx, job)
}

func (jp *JobProcessor) handleJobFailure(job *Job, err error) error {
	jp.incrementFailed()

	if jp.shouldRetryJob(job) {
		return jp.scheduleRetry(job, err)
	}

	job.MarkFailed(err)
	jp.emitEvent(EventJobFailed, job, err, nil)

	if jp.deadLetterQueue != nil {
		jp.moveToDeadLetter(job)
	}

	return err
}

func (jp *JobProcessor) shouldRetryJob(job *Job) bool {
	return job.Attempts < jp.getMaxAttempts(job)
}

func (jp *JobProcessor) getMaxAttempts(job *Job) int {
	if job.MaxAttempts > 0 {
		return job.MaxAttempts
	}
	return jp.retryConfig.MaxAttempts
}

func (jp *JobProcessor) scheduleRetry(job *Job, err error) error {
	job.MarkRetrying(err)
	jp.incrementRetried()

	nextRetryAt := jp.calculateNextRetryTime(job)
	job.ScheduledAt = &nextRetryAt
	job.Status = JobStatusScheduled

	jp.emitEvent(EventJobRetrying, job, err, map[string]interface{}{
		"next_retry_at": nextRetryAt,
		"attempt":       job.Attempts,
	})

	return nil
}

func (jp *JobProcessor) calculateNextRetryTime(job *Job) time.Time {
	baseDelay := jp.retryConfig.BaseDelay
	maxDelay := jp.retryConfig.MaxDelay

	if customDelay, exists := job.GetPayloadValue("retry_delay"); exists {
		if delayStr, ok := customDelay.(string); ok {
			if parsedDelay, err := time.ParseDuration(delayStr); err == nil {
				baseDelay = parsedDelay
			}
		}
	}

	return calculateNextRetryAt(job.Attempts, baseDelay, maxDelay)
}

func (jp *JobProcessor) moveToDeadLetter(job *Job) {
	if err := jp.deadLetterQueue.Push(job); err != nil {
		slog.Error("jobs: could not move job to the dead letter queue", "job", job.ID, "error", err)
	} else {
		jp.emitEvent(EventJobDeadLetter, job, nil, nil)
	}
}

func (jp *JobProcessor) emitEvent(eventType string, job *Job, err error, metadata interface{}) {
	event := &JobEvent{
		Type:      eventType,
		Job:       job,
		Error:     err,
		Timestamp: time.Now(),
		Metadata:  metadata,
	}

	jp.mutex.RLock()
	listeners := make([]EventListener, len(jp.eventListeners))
	copy(listeners, jp.eventListeners)
	jp.mutex.RUnlock()

	// Serialised on purpose. This used to be `go listener.OnEvent(event)`, one
	// goroutine per listener per event, which meant a single listener could run
	// concurrently with itself whenever two workers emitted at once, events
	// arrived out of order, and nothing bounded the goroutine count under load.
	// The obvious listener -- append to a slice -- was therefore racy, and the
	// framework's own tests were written that way.
	//
	// The cost is that a listener now blocks the worker that emitted the event,
	// so listeners must be quick; hand slow work to a channel of your own.
	jp.dispatchMu.Lock()
	defer jp.dispatchMu.Unlock()

	for _, listener := range listeners {
		listener.OnEvent(event)
	}
}

func (jp *JobProcessor) GetMetrics() ProcessorMetrics {
	jp.metricsMu.RLock()
	defer jp.metricsMu.RUnlock()
	return *jp.metrics
}

func (jp *JobProcessor) ResetMetrics() {
	jp.metricsMu.Lock()
	defer jp.metricsMu.Unlock()
	jp.metrics.JobsProcessed = 0
	jp.metrics.JobsCompleted = 0
	jp.metrics.JobsFailed = 0
	jp.metrics.JobsRetried = 0
	jp.metrics.TotalDuration = 0
	jp.metrics.AverageDuration = 0
}

func (jp *JobProcessor) incrementProcessed() {
	jp.metricsMu.Lock()
	defer jp.metricsMu.Unlock()
	jp.metrics.JobsProcessed++
}

func (jp *JobProcessor) incrementCompleted() {
	jp.metricsMu.Lock()
	defer jp.metricsMu.Unlock()
	jp.metrics.JobsCompleted++
}

func (jp *JobProcessor) incrementFailed() {
	jp.metricsMu.Lock()
	defer jp.metricsMu.Unlock()
	jp.metrics.JobsFailed++
}

func (jp *JobProcessor) incrementRetried() {
	jp.metricsMu.Lock()
	defer jp.metricsMu.Unlock()
	jp.metrics.JobsRetried++
}

func (jp *JobProcessor) updateDuration(duration time.Duration) {
	jp.metricsMu.Lock()
	defer jp.metricsMu.Unlock()
	jp.metrics.TotalDuration += duration
	if jp.metrics.JobsProcessed > 0 {
		jp.metrics.AverageDuration = jp.metrics.TotalDuration / time.Duration(jp.metrics.JobsProcessed)
	}
}
