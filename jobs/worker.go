package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync"
	"time"
)

type Worker struct {
	id        string
	queue     Queue
	processor *JobProcessor

	// Two contexts, because stopping is two things. ctx ends when the worker
	// is told to stop: it takes no more jobs. runCtx is the one handlers run
	// under, and it ends only when their time is up. They used to be one
	// context, so telling a worker to stop cancelled the handler it was in the
	// middle of, the handler returned the cancellation as its error, and the
	// job was settled as a failure: every job in flight at every deploy lost
	// an attempt, and one enqueued with a single attempt was failed for good.
	ctx    context.Context
	cancel context.CancelFunc
	runCtx context.Context
	kill   context.CancelFunc

	status     WorkerStatus
	currentJob *Job

	// held identifies the claim being worked, for abandon, which runs on
	// another goroutine. A copy, never the job itself: the handler owns that.
	held *Job

	startedAt     time.Time
	completedJobs int
	failedJobs    int
	mutex         sync.RWMutex

	// done is closed when run returns, so StopAll can tell the difference
	// between "cancelled" and "actually finished".
	done chan struct{}
}

type WorkerStatus string

const (
	WorkerStatusIdle    WorkerStatus = "idle"
	WorkerStatusBusy    WorkerStatus = "busy"
	WorkerStatusStopped WorkerStatus = "stopped"
)

func NewWorker(id string, queue Queue, processor *JobProcessor) *Worker {
	ctx, cancel := context.WithCancel(context.Background())
	runCtx, kill := context.WithCancel(context.Background())
	return &Worker{
		id:        id,
		queue:     queue,
		processor: processor,
		ctx:       ctx,
		cancel:    cancel,
		runCtx:    runCtx,
		kill:      kill,
		status:    WorkerStatusIdle,
		startedAt: time.Now(),
		done:      make(chan struct{}),
	}
}

func (w *Worker) Start() {
	go func() {
		defer close(w.done)
		w.run()
	}()
}

// Wait blocks until the worker's run loop has returned, or ctx expires.
func (w *Worker) Wait(ctx context.Context) error {
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop tells the worker to take no more jobs. The job it is running, if any,
// runs on; Wait returns when it has finished.
func (w *Worker) Stop() {
	w.cancel()
	w.setStatus(WorkerStatusStopped)
}

// abandon gives up waiting for the job the worker is running: the job goes
// back to the queue and the handler's context is cancelled.
//
// In that order. Once the job is released the handler no longer holds it, so
// whatever it returns when it notices the cancellation, or long after if it
// does not look, is not written. The other way round, a prompt handler's
// "context canceled" could be recorded as a failed attempt before the release
// got there.
func (w *Worker) abandon() {
	w.mutex.RLock()
	held := w.held
	w.mutex.RUnlock()

	if held != nil {
		w.giveBack(held)
	}
	w.kill()
}

func (w *Worker) run() {
	for {
		select {
		case <-w.ctx.Done():
			return
		default:
			w.processNextJob()
		}
	}
}

func (w *Worker) processNextJob() {
	job, err := w.queue.Pop(w.ctx)
	if err != nil {
		if err == context.Canceled {
			return
		}
		slog.Error("jobs: could not take a job from the queue", "worker", w.id, "error", err)
		time.Sleep(time.Second)
		return
	}

	// Claimed while the worker was being stopped: Pop hands over a job it had
	// already claimed when its context ended. This worker is not going to run
	// it, so it goes straight back.
	if w.ctx.Err() != nil {
		w.giveBack(job)
		return
	}

	held := &Job{ID: job.ID, lease: job.lease, leased: job.leased}
	w.mutex.Lock()
	w.held = held
	w.mutex.Unlock()

	w.setCurrentJob(job)
	w.setStatus(WorkerStatusBusy)

	// As claimed. ProcessJob's in-memory retry bookkeeping increments this, and
	// the queue already incremented the row when it handed the job over, so
	// settling with the post-processing value would burn two attempts per run.
	claimedAttempts := job.Attempts

	// The handler's context is the worker's until the claim is lost, and then
	// it is cancelled with ErrLeaseLost as its cause.
	jobCtx, cancelJob := context.WithCancelCause(w.runCtx)
	stopLease := w.keepLease(cancelJob, held)

	err = w.processJob(jobCtx, job)

	stopLease()
	cancelJob(nil)

	if _, parked := IsParked(err); w.runCtx.Err() != nil && job.Status != JobStatusCompleted && !parked {
		// Cut off by the end of a shutdown, not failed. Whatever the handler
		// returned on its way out, the job goes back with its attempt, which
		// abandon has usually done already.
		w.giveBack(held)
	} else {
		w.settle(job, claimedAttempts, err)
	}

	w.mutex.Lock()
	if err != nil {
		w.failedJobs++
	} else {
		w.completedJobs++
	}
	w.held = nil
	w.mutex.Unlock()

	w.setCurrentJob(nil)
	if w.ctx.Err() == nil {
		w.setStatus(WorkerStatusIdle)
	}
}

// processJob is ProcessJob with a panic that escapes it made the job's
// failure. executeJob already recovers the handler's own panics; this is for
// the rest, ProcessJob's bookkeeping after the handler and the event
// listeners it calls, which killed the process and left the row claimed for
// the next instance to crash on (#350). The job's status is left as
// ProcessJob had it, so a job whose handler succeeded is still completed.
func (w *Worker) processJob(ctx context.Context, job *Job) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("jobs: processing a job panicked", "worker", w.id, "job", job.ID, "type", job.Type,
				"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			err = fmt.Errorf("jobs: processing panicked: %v", r)
		}
	}()
	return w.processor.ProcessJob(ctx, job)
}

// giveBack returns a job this worker holds and is not going to finish.
func (w *Worker) giveBack(job *Job) {
	leaser, ok := w.queue.(Leaser)
	if !ok {
		// A queue without claims forgot the job when it popped it, so giving
		// it back is pushing it again. Only a job that was never started gets
		// here with more than an ID.
		if job.Type != "" {
			if err := w.queue.Push(job); err != nil {
				slog.Error("jobs: could not return job to queue", "worker", w.id, "job", job.ID, "queue", w.queue.Name(), "error", err)
			}
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()

	// Already released by abandon is the usual case here, and not news.
	if err := leaser.Release(ctx, job); err != nil && !errors.Is(err, ErrLeaseLost) {
		slog.Error("jobs: could not release job", "worker", w.id, "job", job.ID, "error", err)
	}
}

// keepLease extends the claim on a job for as long as its handler runs, and
// cancels the handler when the claim cannot be kept. The returned function
// stops it and waits for it to have stopped.
//
// held is a copy made for this goroutine: the handler owns the job and writes
// to it.
//
// Without this the claim was good for LockTimeout from the moment it was made
// and no longer. With the timeout at one second, four workers and a 3.5 s
// handler, the same job was running three times at once.
func (w *Worker) keepLease(cancel context.CancelCauseFunc, held *Job) (stop func()) {
	leaser, ok := w.queue.(Leaser)
	if !ok {
		return func() {}
	}
	lease := leaser.Lease()
	every := lease / 3
	if every <= 0 {
		return func() {}
	}

	// Stop the handler with a safety margin before the lease expires so another
	// worker cannot claim the job while this handler is still running.
	margin := min(lease/6, 5*time.Second)
	retryDelay := max(every/4, 10*time.Millisecond)

	// Not w.ctx: a worker that has been told to stop still holds the job it is
	// finishing. extendBase ends only when stop() is called after the handler
	// returns, so an in-flight Extend never blocks settling Complete.
	extendBase, cancelExtend := context.WithCancel(context.Background())
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		// When the claim was last known to be ours (conservatively recorded at
		// the start of each successful Extend, matching locked_at in the DB).
		// At first that is when the claim was made. It used to be now, after
		// the claim's answer had come back: one slow answer and the first
		// Extend, a full every from here, arrived after the claim had
		// expired, and the margin was counted from the wrong moment (#292).
		confirmed := held.leased
		if confirmed.IsZero() {
			confirmed = time.Now()
		}
		wait := max(0, time.Until(confirmed.Add(every)))

		for {
			timer := time.NewTimer(wait)
			select {
			case <-extendBase.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			// Give Extend the remaining safe window up to lease-margin rather
			// than cutting it off at every (= lease/3). With timeout == every,
			// a single slow extension arrived at since_confirmed >= 2*every ==
			// lease-every and cancelled the handler with no retry even though a
			// third of the lease still remained (#190).
			giveUpAt := confirmed.Add(lease - margin)
			remaining := time.Until(giveUpAt)
			if remaining <= 0 {
				slog.Error("jobs: could not extend the claim on a running job; cancelling the handler",
					"worker", w.id, "job", held.ID, "since_confirmed", time.Since(confirmed).Round(time.Millisecond).String(), "error", context.DeadlineExceeded)
				cancel(fmt.Errorf("%w: it could not be extended: %v", ErrLeaseLost, context.DeadlineExceeded))
				return
			}

			attemptStart := time.Now()
			ctx, done := context.WithTimeout(extendBase, remaining)
			err := leaser.Extend(ctx, held)
			done()

			if extendBase.Err() != nil {
				return
			}

			switch {
			case err == nil:
				confirmed = attemptStart
				wait = max(0, time.Until(confirmed.Add(every)))

			case errors.Is(err, ErrLeaseLost):
				slog.Warn("jobs: lost the claim on a running job; cancelling the handler", "worker", w.id, "job", held.ID)
				cancel(ErrLeaseLost)
				return

			case !time.Now().Before(giveUpAt):
				// Not known to be lost, but not known to be held either, and
				// the safety margin before expiry is gone. A handler that cannot
				// show it holds its job has to stop: carrying on is how the
				// job comes to be running twice.
				slog.Error("jobs: could not extend the claim on a running job; cancelling the handler",
					"worker", w.id, "job", held.ID, "since_confirmed", time.Since(confirmed).Round(time.Millisecond).String(), "error", err)
				cancel(fmt.Errorf("%w: it could not be extended: %v", ErrLeaseLost, err))
				return

			default:
				slog.Warn("jobs: could not extend the claim on a running job, will try again", "worker", w.id, "job", held.ID, "error", err)
				wait = max(0, min(retryDelay, time.Until(giveUpAt)))
			}
		}
	}()

	return func() {
		cancelExtend()
		<-stopped
	}
}

// settleTimeout bounds how long recording an outcome may take.
//
// It is deliberately generous relative to a single UPDATE: this runs during
// shutdown too, and a settle that gives up leaves the job looking abandoned.
const settleTimeout = 5 * time.Second

// settle records how the job ended, for queues that need telling.
func (w *Worker) settle(job *Job, claimedAttempts int, err error) {
	if parked, ok := IsParked(err); ok {
		w.park(job, parked)
		return
	}

	settler, ok := w.queue.(Settler)
	if !ok {
		return
	}

	// Neither of the worker's contexts. Shutdown is exactly the moment the
	// outcome must still be written -- otherwise every job in flight when the
	// process stopped looks abandoned and runs a second time on the next boot.
	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()

	if job.Status == JobStatusCompleted {
		w.logSettle(job, "mark completed", settler.Complete(ctx, job))
		return
	}

	// ProcessJob returns nil when it has scheduled an in-memory retry, so the
	// job's own status is the authority on what happened, not the error.
	cause := err
	if cause == nil {
		cause = fmt.Errorf("%s", job.Error)
	}

	claimed := *job
	claimed.Attempts = claimedAttempts

	w.logSettle(job, "record the failure of", settler.Fail(ctx, &claimed, cause))
}

// logSettle reports a write that did not happen. Losing the claim is its own
// line, because it is not a database error: the handler ran past its lease,
// another worker has the job, and this worker's result was thrown away.
func (w *Worker) logSettle(job *Job, what string, err error) {
	switch {
	case err == nil:
	case errors.Is(err, ErrLeaseLost):
		slog.Warn("jobs: no longer holds the job, so did not "+what+" it; another worker has it or has finished it",
			"worker", w.id, "job", job.ID)
	default:
		slog.Error("jobs: could not "+what+" job", "worker", w.id, "job", job.ID, "error", err)
	}
}

// park suspends a workflow that is waiting on time or on an event.
func (w *Worker) park(job *Job, parked *Parked) {
	parker, ok := w.queue.(Parker)
	if !ok {
		// Loudly. On a MemoryQueue the job was removed by Pop and there is no
		// row to reschedule, so the workflow is gone -- and a workflow that
		// vanishes at its first Sleep is worth more than a silent return.
		slog.Error("jobs: job parked but the queue cannot park jobs, so the workflow is lost; use a durable queue such as SQLQueue",
			"worker", w.id, "job", job.ID, "until", parked.Until.Format(time.RFC3339), "why", parked.Why, "queue", w.queue.Name())
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()

	w.logSettle(job, "park", parker.Park(ctx, job, parked.Until))
}

func (w *Worker) setStatus(status WorkerStatus) {
	w.mutex.Lock()
	w.status = status
	w.mutex.Unlock()
}

func (w *Worker) setCurrentJob(job *Job) {
	w.mutex.Lock()
	w.currentJob = job
	w.mutex.Unlock()
}

func (w *Worker) GetStatus() WorkerStatus {
	w.mutex.RLock()
	defer w.mutex.RUnlock()
	return w.status
}

func (w *Worker) GetCurrentJob() *Job {
	w.mutex.RLock()
	defer w.mutex.RUnlock()
	return w.currentJob
}

func (w *Worker) GetStats() WorkerStats {
	w.mutex.RLock()
	defer w.mutex.RUnlock()

	return WorkerStats{
		ID:            w.id,
		Status:        w.status,
		Queue:         w.queue.Name(),
		StartedAt:     w.startedAt,
		CompletedJobs: w.completedJobs,
		FailedJobs:    w.failedJobs,
		CurrentJob:    w.currentJob,
		Uptime:        time.Since(w.startedAt),
	}
}

type WorkerStats struct {
	ID            string        `json:"id"`
	Status        WorkerStatus  `json:"status"`
	Queue         string        `json:"queue"`
	StartedAt     time.Time     `json:"started_at"`
	CompletedJobs int           `json:"completed_jobs"`
	FailedJobs    int           `json:"failed_jobs"`
	CurrentJob    *Job          `json:"current_job,omitempty"`
	Uptime        time.Duration `json:"uptime"`
}

type WorkerPool struct {
	workers   map[string]*Worker
	processor *JobProcessor
	mutex     sync.RWMutex

	// nextID is monotonic and never reused. IDs used to be derived from
	// len(workers)+1 or a loop index, which collided with live workers during
	// scale-down/scale-up and overwrote them in the map without stopping them.
	nextID int
}

// workerStopTimeout is how long jobs in flight are given to finish when the
// caller of a stop did not say.
const workerStopTimeout = 10 * time.Second

// nextWorkerID returns an unused worker ID. The caller must hold wp.mutex.
func (wp *WorkerPool) nextWorkerID(queueName string) string {
	wp.nextID++
	return fmt.Sprintf("%s-worker-%d", queueName, wp.nextID)
}

func NewWorkerPool(processor *JobProcessor) *WorkerPool {
	return &WorkerPool{
		workers:   make(map[string]*Worker),
		processor: processor,
	}
}

func (wp *WorkerPool) AddWorker(queueName string, queue Queue) string {
	wp.mutex.Lock()
	defer wp.mutex.Unlock()

	workerID := wp.nextWorkerID(queueName)
	worker := NewWorker(workerID, queue, wp.processor)
	wp.workers[workerID] = worker
	worker.Start()

	return workerID
}

func (wp *WorkerPool) RemoveWorker(workerID string) error {
	wp.mutex.Lock()
	defer wp.mutex.Unlock()

	worker, exists := wp.workers[workerID]
	if !exists {
		return fmt.Errorf("worker %s not found", workerID)
	}

	worker.Stop()
	delete(wp.workers, workerID)
	return nil
}

func (wp *WorkerPool) GetWorker(workerID string) (*Worker, error) {
	wp.mutex.RLock()
	defer wp.mutex.RUnlock()

	worker, exists := wp.workers[workerID]
	if !exists {
		return nil, fmt.Errorf("worker %s not found", workerID)
	}

	return worker, nil
}

func (wp *WorkerPool) ListWorkers() []string {
	wp.mutex.RLock()
	defer wp.mutex.RUnlock()

	workerIDs := make([]string, 0, len(wp.workers))
	for id := range wp.workers {
		workerIDs = append(workerIDs, id)
	}

	return workerIDs
}

func (wp *WorkerPool) GetAllWorkerStats() []WorkerStats {
	wp.mutex.RLock()
	defer wp.mutex.RUnlock()

	stats := make([]WorkerStats, 0, len(wp.workers))
	for _, worker := range wp.workers {
		stats = append(stats, worker.GetStats())
	}

	return stats
}

// StopAll is Shutdown with workerStopTimeout for the jobs in flight.
func (wp *WorkerPool) StopAll() {
	ctx, cancel := context.WithTimeout(context.Background(), workerStopTimeout)
	defer cancel()
	wp.Shutdown(ctx)
}

// Shutdown stops every worker taking jobs, waits until ctx is done for the
// jobs in flight to finish, and returns what is still running then to its
// queue.
//
// It used to cancel and return immediately, so a worker mid-handler kept
// running after "Job manager stopped" was logged -- and Tjo.Shutdown then
// closed the database pool underneath it. Then it cancelled and waited, which
// settled every job in flight as a failure. A job still running at the
// deadline has not failed: it is released, with the attempt it was using, and
// runs from the start on whichever instance claims it next.
func (wp *WorkerPool) Shutdown(ctx context.Context) {
	wp.mutex.Lock()
	stopping := make([]*Worker, 0, len(wp.workers))
	for _, worker := range wp.workers {
		worker.Stop()
		stopping = append(stopping, worker)
	}
	wp.workers = make(map[string]*Worker)
	wp.mutex.Unlock()

	// Wait outside the lock: a worker finishing a job must not have to
	// contend for wp.mutex in order to exit.
	for _, worker := range stopping {
		if worker.Wait(ctx) == nil {
			continue
		}
		select {
		case <-worker.done:
			// Finished as the deadline passed.
		default:
			slog.Warn("jobs: worker was still running a job when the time to stop ran out; the job goes back to the queue", "worker", worker.id)
			worker.abandon()
		}
	}
}

func (wp *WorkerPool) GetActiveWorkers() int {
	wp.mutex.RLock()
	defer wp.mutex.RUnlock()

	count := 0
	for _, worker := range wp.workers {
		if worker.GetStatus() != WorkerStatusStopped {
			count++
		}
	}

	return count
}

func (wp *WorkerPool) GetBusyWorkers() int {
	wp.mutex.RLock()
	defer wp.mutex.RUnlock()

	count := 0
	for _, worker := range wp.workers {
		if worker.GetStatus() == WorkerStatusBusy {
			count++
		}
	}

	return count
}

func (wp *WorkerPool) ScaleQueue(queueName string, queue Queue, targetWorkers int) error {
	wp.mutex.Lock()
	defer wp.mutex.Unlock()

	currentWorkers := 0
	var queueWorkers []string

	for id, worker := range wp.workers {
		if worker.queue.Name() == queueName {
			queueWorkers = append(queueWorkers, id)
			if worker.GetStatus() != WorkerStatusStopped {
				currentWorkers++
			}
		}
	}

	// Sort so scale-down picks the same victims every time. queueWorkers is
	// built by ranging a map, so without this it stopped an arbitrary subset
	// and the surviving IDs were unpredictable.
	sort.Strings(queueWorkers)

	if currentWorkers < targetWorkers {
		for i := currentWorkers; i < targetWorkers; i++ {
			workerID := wp.nextWorkerID(queueName)
			worker := NewWorker(workerID, queue, wp.processor)
			wp.workers[workerID] = worker
			worker.Start()
		}
	} else if currentWorkers > targetWorkers {
		stopCount := currentWorkers - targetWorkers
		for i := 0; i < stopCount && i < len(queueWorkers); i++ {
			worker := wp.workers[queueWorkers[i]]
			worker.Stop()
			delete(wp.workers, queueWorkers[i])
		}
	}

	return nil
}
