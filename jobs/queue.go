package jobs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

type Queue interface {
	Push(job *Job) error
	Pop(ctx context.Context) (*Job, error)
	Peek() (*Job, error)
	Size() int
	Name() string
	Clear() error
}

// Settler is a Queue whose jobs outlive being popped, so how they ended has to
// be recorded rather than implied.
//
// MemoryQueue does not need this: Pop removes the job from the slice, so a
// completed job is gone by virtue of having been taken. SQLQueue only *claims*
// the row -- it stays, at status 'running', with a lock that expires. Something
// has to write the outcome back, and until this interface existed nothing did:
// a worker ran the job, the row stayed claimed, the lock went stale after
// LockTimeout, and the next worker ran the same job again. Forever, every five
// minutes, with nothing failing and nothing logged.
//
// Worker settles through this when its queue implements it, which is what makes
// durable workflows meaningful -- replay is only useful on a queue that can
// tell a finished job from an abandoned one.
type Settler interface {
	// Complete records that the job finished successfully.
	Complete(ctx context.Context, job *Job) error

	// Fail records a failure, scheduling a retry while attempts remain.
	Fail(ctx context.Context, job *Job, cause error) error
}

// ErrLeaseLost is returned when a job is settled, parked, extended or released
// by a worker that no longer holds it: its claim expired and the job was taken
// by another worker, or was settled already. Nothing was written. The job is
// somebody else's now, and what this worker made of it is not the outcome.
var ErrLeaseLost = errors.New("jobs: the claim on this job is no longer held")

// Leaser is a Queue whose claims are leases: a claimed job goes back to the
// queue unless the worker holding it keeps saying that it still is.
//
// A lease that cannot be extended has to be longer than the longest job, and
// then a crash stalls its job for that long. Worse, a job longer than the
// lease is handed to a second worker while the first is still running it. The
// lock was five minutes and a handler may run for thirty.
type Leaser interface {
	// Lease is how long a claim lasts when it is not extended.
	Lease() time.Duration

	// Extend renews the claim on a job. ErrLeaseLost if it is no longer held.
	Extend(ctx context.Context, job *Job) error

	// Release gives a claimed job back as if it had not been claimed: waiting,
	// and without the attempt the claim counted. ErrLeaseLost if it is no
	// longer held. For a worker that is shutting down, which has not failed
	// the job and has not finished it.
	Release(ctx context.Context, job *Job) error
}

// Parker is a Queue that can suspend a job until a later time.
//
// This is what durable workflows need beyond retries: Sleep and WaitForEvent
// are not failures and must not spend the job's attempts, or a workflow with
// four sleeps and three retries would die of waiting.
type Parker interface {
	// Park reschedules a claimed job for later without counting an attempt.
	Park(ctx context.Context, job *Job, until time.Time) error
}

type MemoryQueue struct {
	name  string
	jobs  []*Job
	mutex sync.RWMutex

	// notify wakes a waiting Pop as soon as something is pushed, instead of
	// making it sit out the remainder of a 100ms sleep. Buffered by one: it is
	// a wakeup signal, not a job handoff.
	notify chan struct{}
}

// scheduledPollInterval bounds how long Pop waits when nothing was pushed.
// Scheduled jobs become ready with the passage of time rather than on a push,
// so the wait cannot be indefinite.
const scheduledPollInterval = 100 * time.Millisecond

func NewMemoryQueue(name string) *MemoryQueue {
	return &MemoryQueue{
		name:   name,
		jobs:   make([]*Job, 0),
		notify: make(chan struct{}, 1),
	}
}

// Push stores a copy of job. The queue owns its jobs outright: workers mutate
// the job they popped, and letting the caller keep a pointer to the same object
// made Job.Status race between the caller's goroutine and Job.MarkRunning on a
// worker. See issue #24.
func (mq *MemoryQueue) Push(job *Job) error {
	if err := stampTenant(context.Background(), job); err != nil {
		return err
	}
	mq.mutex.Lock()
	defer mq.mutex.Unlock()

	job.Queue = mq.name
	job.Deduplicated = false

	if job.UniqueKey != "" {
		for _, existing := range mq.jobs {
			if existing.UniqueKey == job.UniqueKey {
				job.Deduplicated = true
				return nil
			}
		}
	}

	queued := job.Clone()
	mq.jobs = append(mq.jobs, queued)

	// Non-blocking: if a signal is already pending, a waiting Pop will scan
	// anyway and find both jobs.
	select {
	case mq.notify <- struct{}{}:
	default:
	}

	sort.Slice(mq.jobs, func(i, j int) bool {
		if mq.jobs[i].Priority != mq.jobs[j].Priority {
			return getQueuePriority(mq.jobs[i].Priority) > getQueuePriority(mq.jobs[j].Priority)
		}
		return mq.jobs[i].CreatedAt.Before(mq.jobs[j].CreatedAt)
	})

	return nil
}

func (mq *MemoryQueue) Pop(ctx context.Context) (*Job, error) {
	timer := time.NewTimer(scheduledPollInterval)
	defer timer.Stop()

	for {
		mq.mutex.Lock()
		for i, job := range mq.jobs {
			if job.IsReady() {
				mq.jobs = append(mq.jobs[:i], mq.jobs[i+1:]...)
				mq.mutex.Unlock()
				return job, nil
			}
		}
		mq.mutex.Unlock()

		// Previously an unconditional 100ms sleep, which put up to that much
		// latency between enqueueing a job and a worker starting it, and made
		// every idle worker wake ten times a second for nothing.
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(scheduledPollInterval)

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-mq.notify:
		case <-timer.C:
		}
	}
}

// Peek returns a copy of the next ready job. The job stays in the queue, so
// handing out the pointer would let the caller read fields a worker is about
// to write.
func (mq *MemoryQueue) Peek() (*Job, error) {
	mq.mutex.RLock()
	defer mq.mutex.RUnlock()

	for _, job := range mq.jobs {
		if job.IsReady() {
			return job.Clone(), nil
		}
	}

	return nil, fmt.Errorf("no ready jobs in queue")
}

func (mq *MemoryQueue) Size() int {
	mq.mutex.RLock()
	defer mq.mutex.RUnlock()
	return len(mq.jobs)
}

func (mq *MemoryQueue) Name() string {
	return mq.name
}

func (mq *MemoryQueue) Clear() error {
	mq.mutex.Lock()
	defer mq.mutex.Unlock()
	mq.jobs = mq.jobs[:0]
	return nil
}

// GetJobs returns copies of the queued jobs. Copying the slice alone still
// handed out the same underlying jobs.
func (mq *MemoryQueue) GetJobs() []*Job {
	mq.mutex.RLock()
	defer mq.mutex.RUnlock()

	jobs := make([]*Job, len(mq.jobs))
	for i, job := range mq.jobs {
		jobs[i] = job.Clone()
	}
	return jobs
}

func (mq *MemoryQueue) GetJobsByStatus(status JobStatus) []*Job {
	mq.mutex.RLock()
	defer mq.mutex.RUnlock()

	var jobs []*Job
	for _, job := range mq.jobs {
		if job.Status == status {
			jobs = append(jobs, job.Clone())
		}
	}
	return jobs
}

// PromoteScheduled flips scheduled jobs whose time has come to pending, under
// the queue's own lock. The manager used to do this by mutating the pointers
// GetJobsByStatus handed back, from the scheduler goroutine, while workers were
// reading the same jobs.
func (mq *MemoryQueue) PromoteScheduled() int {
	mq.mutex.Lock()
	defer mq.mutex.Unlock()

	promoted := 0
	now := time.Now()
	for _, job := range mq.jobs {
		if job.Status == JobStatusScheduled && job.ScheduledAt != nil && !job.ScheduledAt.After(now) {
			job.Status = JobStatusPending
			job.UpdatedAt = now
			promoted++
		}
	}
	return promoted
}

func (mq *MemoryQueue) RemoveJob(jobID string) error {
	mq.mutex.Lock()
	defer mq.mutex.Unlock()

	for i, job := range mq.jobs {
		if job.ID == jobID {
			mq.jobs = append(mq.jobs[:i], mq.jobs[i+1:]...)
			return nil
		}
	}

	return fmt.Errorf("job with ID %s not found", jobID)
}

type PriorityQueue struct {
	*MemoryQueue
}

func NewPriorityQueue(name string) *PriorityQueue {
	return &PriorityQueue{
		MemoryQueue: NewMemoryQueue(name),
	}
}

type DelayedQueue struct {
	*MemoryQueue
}

func NewDelayedQueue(name string) *DelayedQueue {
	return &DelayedQueue{
		MemoryQueue: NewMemoryQueue(name),
	}
}

func (dq *DelayedQueue) Push(job *Job) error {
	if job.ScheduledAt == nil {
		now := time.Now()
		job.ScheduledAt = &now
	}
	job.Status = JobStatusScheduled
	return dq.MemoryQueue.Push(job)
}

type QueueManager struct {
	queues   map[string]Queue
	newQueue func(name string) Queue
	mutex    sync.RWMutex
}

func NewQueueManager() *QueueManager {
	return &QueueManager{
		queues:   make(map[string]Queue),
		newQueue: func(name string) Queue { return NewMemoryQueue(name) },
	}
}

func (qm *QueueManager) RegisterQueue(name string, queue Queue) {
	qm.mutex.Lock()
	defer qm.mutex.Unlock()
	qm.queues[name] = queue
}

func (qm *QueueManager) GetQueue(name string) (Queue, error) {
	qm.mutex.RLock()
	defer qm.mutex.RUnlock()

	queue, exists := qm.queues[name]
	if !exists {
		return nil, fmt.Errorf("queue %s not found", name)
	}

	return queue, nil
}

func (qm *QueueManager) GetOrCreateQueue(name string) Queue {
	qm.mutex.Lock()
	defer qm.mutex.Unlock()

	if queue, exists := qm.queues[name]; exists {
		return queue
	}

	queue := qm.newQueue(name)
	qm.queues[name] = queue
	return queue
}

func (qm *QueueManager) ListQueues() []string {
	qm.mutex.RLock()
	defer qm.mutex.RUnlock()

	names := make([]string, 0, len(qm.queues))
	for name := range qm.queues {
		names = append(names, name)
	}

	return names
}

func (qm *QueueManager) GetQueueStats() map[string]QueueStats {
	qm.mutex.RLock()
	defer qm.mutex.RUnlock()

	stats := make(map[string]QueueStats)
	for name, queue := range qm.queues {
		if memQueue, ok := queue.(*MemoryQueue); ok {
			stats[name] = QueueStats{
				Name:      name,
				Size:      memQueue.Size(),
				Pending:   len(memQueue.GetJobsByStatus(JobStatusPending)),
				Running:   len(memQueue.GetJobsByStatus(JobStatusRunning)),
				Completed: len(memQueue.GetJobsByStatus(JobStatusCompleted)),
				Failed:    len(memQueue.GetJobsByStatus(JobStatusFailed)),
				Scheduled: len(memQueue.GetJobsByStatus(JobStatusScheduled)),
			}
		} else {
			stats[name] = QueueStats{
				Name: name,
				Size: queue.Size(),
			}
		}
	}

	return stats
}

func (qm *QueueManager) ClearQueue(name string) error {
	qm.mutex.RLock()
	defer qm.mutex.RUnlock()

	queue, exists := qm.queues[name]
	if !exists {
		return fmt.Errorf("queue %s not found", name)
	}

	return queue.Clear()
}

func (qm *QueueManager) RemoveQueue(name string) error {
	qm.mutex.Lock()
	defer qm.mutex.Unlock()

	if _, exists := qm.queues[name]; !exists {
		return fmt.Errorf("queue %s not found", name)
	}

	delete(qm.queues, name)
	return nil
}

type QueueStats struct {
	Name      string `json:"name"`
	Size      int    `json:"size"`
	Pending   int    `json:"pending"`
	Running   int    `json:"running"`
	Completed int    `json:"completed"`
	Failed    int    `json:"failed"`
	Scheduled int    `json:"scheduled"`
}
