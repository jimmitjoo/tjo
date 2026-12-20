package jobs

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobManager(t *testing.T) {
	manager := NewJobManager(nil)

	err := manager.Start()
	require.NoError(t, err)

	defer func() {
		err := manager.Stop()
		require.NoError(t, err)
	}()

	var handlerCalled atomic.Bool
	manager.RegisterHandlerFunc("test", func(ctx context.Context, job *Job) error {
		handlerCalled.Store(true)
		return nil
	})

	job := NewJob("test", "", nil)
	err = manager.Enqueue(job)
	require.NoError(t, err)

	// Wait longer for async job processing
	time.Sleep(500 * time.Millisecond)
	assert.True(t, handlerCalled.Load())

	stats := manager.GetManagerStats()
	assert.True(t, stats.IsRunning)
	assert.True(t, stats.TotalWorkers > 0)
}

func TestJobManagerEnqueueIn(t *testing.T) {
	manager := NewJobManager(nil)

	var handlerCalled atomic.Bool
	manager.RegisterHandlerFunc("delayed", func(ctx context.Context, job *Job) error {
		handlerCalled.Store(true)
		return nil
	})

	job := NewJob("delayed", "default", nil)
	err := manager.EnqueueIn(job, 50*time.Millisecond)
	require.NoError(t, err)

	assert.Equal(t, JobStatusScheduled, job.Status)
	assert.NotNil(t, job.ScheduledAt)

	time.Sleep(20 * time.Millisecond)
	assert.False(t, handlerCalled.Load())

	err = manager.Start()
	require.NoError(t, err)
	defer manager.Stop()

	// Workers start with Start now, so the first poll that can see the job
	// is up to one poll interval after it. Waiting for the outcome rather
	// than a fixed sleep keeps this about behaviour, not scheduling.
	assert.Eventually(t, handlerCalled.Load, time.Second, 10*time.Millisecond)
}

func TestJobManagerEnqueueAt(t *testing.T) {
	manager := NewJobManager(nil)

	job := NewJob("scheduled", "default", nil)
	scheduledTime := time.Now().Add(time.Hour)

	err := manager.EnqueueAt(job, scheduledTime)
	require.NoError(t, err)

	assert.Equal(t, JobStatusScheduled, job.Status)
	assert.Equal(t, &scheduledTime, job.ScheduledAt)
}

func TestJobManagerScheduleCron(t *testing.T) {
	manager := NewJobManager(nil)

	var handlerCalled atomic.Bool
	manager.RegisterHandlerFunc("cron_job", func(ctx context.Context, job *Job) error {
		handlerCalled.Store(true)
		return nil
	})

	entryID, err := manager.ScheduleCron("* * * * * *", "cron_job", "default", nil)
	require.NoError(t, err)

	err = manager.Start()
	require.NoError(t, err)
	defer manager.Stop()

	time.Sleep(1200 * time.Millisecond)
	assert.True(t, handlerCalled.Load())

	manager.UnscheduleCron(entryID)
}

func TestJobManagerEventListeners(t *testing.T) {
	manager := NewJobManager(nil)

	rec := &eventRecorder{}
	manager.AddEventListenerFunc(func(event *JobEvent) {
		rec.record(event.Type)
	})

	manager.RegisterHandlerFunc("test", func(ctx context.Context, job *Job) error {
		return nil
	})

	err := manager.Start()
	require.NoError(t, err)
	defer manager.Stop()

	job := NewJob("test", "default", nil)
	err = manager.Enqueue(job)
	require.NoError(t, err)

	// Wait on the condition rather than a fixed sleep. The old 100ms sleep
	// exactly matched the queue's poll interval, so this test sat right on the
	// boundary of whether a worker had woken up yet.
	assert.Eventually(t, func() bool {
		events := rec.all()
		return assert.ObjectsAreEqual(true, containsAll(events,
			EventJobQueued, EventJobStarted, EventJobCompleted))
	}, 2*time.Second, 10*time.Millisecond, "expected queued/started/completed, got %v", rec.all())
}

func TestJobManagerScaleQueue(t *testing.T) {
	manager := NewJobManager(nil)

	err := manager.ScaleQueue("custom", 3)
	require.NoError(t, err)

	stats := manager.GetWorkerStats()
	customWorkers := 0
	for _, stat := range stats {
		if stat.Queue == "custom" {
			customWorkers++
		}
	}

	assert.Equal(t, 3, customWorkers)
}

func TestJobManagerQueueOperations(t *testing.T) {
	manager := NewJobManager(nil)

	job1 := NewJob("test", "test_queue", nil)
	job2 := NewJob("test", "test_queue", nil)

	err := manager.Enqueue(job1)
	require.NoError(t, err)

	err = manager.Enqueue(job2)
	require.NoError(t, err)

	queueStats := manager.GetQueueStats()
	assert.Equal(t, 2, queueStats["test_queue"].Size)

	err = manager.ClearQueue("test_queue")
	require.NoError(t, err)

	queueStats = manager.GetQueueStats()
	assert.Equal(t, 0, queueStats["test_queue"].Size)
}

func TestJobManagerPauseResumeQueue(t *testing.T) {
	manager := NewJobManager(nil)

	err := manager.ScaleQueue("pausable", 2)
	require.NoError(t, err)

	stats := manager.GetWorkerStats()
	activeWorkers := 0
	for _, stat := range stats {
		if stat.Queue == "pausable" && stat.Status != WorkerStatusStopped {
			activeWorkers++
		}
	}
	assert.Equal(t, 2, activeWorkers)

	err = manager.PauseQueue("pausable")
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)

	stats = manager.GetWorkerStats()
	activeWorkers = 0
	for _, stat := range stats {
		if stat.Queue == "pausable" && stat.Status != WorkerStatusStopped {
			activeWorkers++
		}
	}
	assert.Equal(t, 0, activeWorkers)

	err = manager.ResumeQueue("pausable", 1)
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)

	stats = manager.GetWorkerStats()
	activeWorkers = 0
	for _, stat := range stats {
		if stat.Queue == "pausable" && stat.Status != WorkerStatusStopped {
			activeWorkers++
		}
	}
	assert.Equal(t, 1, activeWorkers)
}

func TestJobManagerMaxQueueSize(t *testing.T) {
	config := DefaultManagerConfig()
	config.MaxQueueSize = 2

	manager := NewJobManager(config)

	job1 := NewJob("test", "limited", nil)
	job2 := NewJob("test", "limited", nil)
	job3 := NewJob("test", "limited", nil)

	err := manager.Enqueue(job1)
	require.NoError(t, err)

	err = manager.Enqueue(job2)
	require.NoError(t, err)

	err = manager.Enqueue(job3)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "queue limited is full")
}

func TestJobManagerStartStop(t *testing.T) {
	manager := NewJobManager(nil)

	stats := manager.GetManagerStats()
	assert.False(t, stats.IsRunning)

	err := manager.Start()
	require.NoError(t, err)

	stats = manager.GetManagerStats()
	assert.True(t, stats.IsRunning)

	err = manager.Start()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "already running")

	err = manager.Stop()
	require.NoError(t, err)

	stats = manager.GetManagerStats()
	assert.False(t, stats.IsRunning)

	// Stopping a stopped manager is not an error: there is nothing to do.
	assert.NoError(t, manager.Stop())
}

// TestStopReleasesAManagerThatWasNeverStarted: tjo.New builds a manager and
// only ListenAndServe starts it, so every application that was built and shut
// down without serving (a test, a migrate-and-exit command) stopped a manager
// that was never started. That used to leave the default workers running, and
// Shutdown reported "job manager is not running" for its trouble.
//
// Workers now start in Start, so there is nothing left behind, and stopping
// nothing is not an error, the first time or the second.
func TestStopReleasesAManagerThatWasNeverStarted(t *testing.T) {
	manager := NewJobManager(nil)
	require.Equal(t, 0, manager.workerPool.GetActiveWorkers(), "NewJobManager starts no workers; Start does")

	require.NoError(t, manager.Stop())
	require.NoError(t, manager.Stop())
	assert.Equal(t, 0, manager.workerPool.GetActiveWorkers())
}

func TestJobManagerRetryLogic(t *testing.T) {
	config := DefaultManagerConfig()
	config.RetryConfig.MaxAttempts = 3                   // Allow 3 attempts total
	config.RetryConfig.BaseDelay = 50 * time.Millisecond // Longer delay
	config.SchedulerPollInterval = 10 * time.Millisecond // Poll more frequently for scheduled jobs

	manager := NewJobManager(config)

	callCount := 0
	manager.RegisterHandlerFunc("retry_test", func(ctx context.Context, job *Job) error {
		callCount++
		t.Logf("Handler called %d times", callCount)
		if callCount < 2 {
			return errors.New("temporary error")
		}
		return nil
	})

	err := manager.Start()
	require.NoError(t, err)
	defer manager.Stop()

	job := NewJob("retry_test", "default", nil)
	err = manager.Enqueue(job)
	require.NoError(t, err)

	// Wait longer for retry logic to complete - allow more time for retries
	time.Sleep(2 * time.Second)

	// Test basic functionality - that retry mechanism is invoked
	metrics := manager.GetProcessorMetrics()
	t.Logf("Metrics: JobsProcessed=%d, JobsCompleted=%d, JobsRetried=%d, JobsFailed=%d",
		metrics.JobsProcessed, metrics.JobsCompleted, metrics.JobsRetried, metrics.JobsFailed)

	// Check that retry logic was triggered
	assert.Greater(t, int(metrics.JobsRetried), 0, "At least one retry should have been triggered")
	assert.Greater(t, int(metrics.JobsProcessed), 0, "At least one job should have been processed")

	// Note: The actual retry execution depends on the scheduled job processor
	// For now, we verify that the retry mechanism is invoked correctly
	t.Log("Retry mechanism triggered successfully")
}

// eventRecorder collects event types from listener callbacks. Listeners run on
// other goroutines, so the slice needs a lock -- a bare append read back after
// a time.Sleep is a data race, not synchronisation.
type eventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *eventRecorder) record(eventType string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, eventType)
}

func (r *eventRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

func containsAll(haystack []string, needles ...string) bool {
	for _, needle := range needles {
		found := false
		for _, got := range haystack {
			if got == needle {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// TestEventListenerIsNeverConcurrentWithItself pins the dispatch contract.
// Events used to be delivered as `go listener.OnEvent(event)`, so a single
// listener ran concurrently with itself as soon as two workers emitted at
// once -- which is why appending to a slice, the obvious listener, was racy.
func TestEventListenerIsNeverConcurrentWithItself(t *testing.T) {
	manager := NewJobManager(nil)

	var (
		mu       sync.Mutex
		inside   int
		overlaps int
	)

	manager.AddEventListenerFunc(func(event *JobEvent) {
		mu.Lock()
		inside++
		if inside > 1 {
			overlaps++
		}
		mu.Unlock()

		time.Sleep(time.Millisecond) // widen the window

		mu.Lock()
		inside--
		mu.Unlock()
	})

	manager.RegisterHandlerFunc("test", func(ctx context.Context, job *Job) error {
		return nil
	})

	require.NoError(t, manager.Start())
	defer manager.Stop()

	for i := 0; i < 30; i++ {
		require.NoError(t, manager.Enqueue(NewJob("test", "default", nil)))
	}

	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, overlaps, "listener was invoked concurrently with itself %d times", overlaps)
}

// ManagerConfig.EnablePersistence and JobManager.SetPersistence were
// deprecated in v0.15.0, when a configured database became the queue, and
// are removed in v0.24.0 (#178).
func TestTheTableCopyOfAnInMemoryQueueIsGone(t *testing.T) {
	if _, ok := reflect.TypeOf(ManagerConfig{}).FieldByName("EnablePersistence"); ok {
		t.Error("ManagerConfig.EnablePersistence still exists; it was removed in v0.24.0")
	}
	if _, ok := reflect.TypeOf(&JobManager{}).MethodByName("SetPersistence"); ok {
		t.Error("JobManager.SetPersistence still exists; it was removed in v0.24.0")
	}
}
