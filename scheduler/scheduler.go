// Package scheduler runs recurring tasks on cron expressions across one or
// more application instances.
//
// In a multi-instance deployment, an ordinary in-process cron runs every
// nightly job once per server. Tasks registered here can opt into
// OnOneInstance (tick-slot fencing via cache.Locker so at most one instance
// runs each scheduled tick even under clock skew), WithoutOverlapping (an
// auto-extended overlap lock that cancels the task context if the lock is
// lost), Dispatch (enqueue onto the job queue instead of running inline), and
// OnMissedRun (skip or run once after downtime using process start time as the
// boundary).
//
// All cron expressions are evaluated in UTC so instances in different server
// timezones compute identical tick slots.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/cache"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/robfig/cron/v3"
)

var (
	// ErrNoLocker is returned when a task requests OnOneInstance without a
	// cache.Locker configured on the scheduler. Failing closed prevents a
	// multi-instance deployment from silently running a singleton task on every
	// instance.
	ErrNoLocker = errors.New("scheduler: OnOneInstance requires a cache.Locker (redis or database cache)")

	// ErrNoEnqueuer is returned by Dispatch when no job enqueuer is configured.
	ErrNoEnqueuer = errors.New("scheduler: Dispatch requires a job enqueuer")
)

const (
	defaultOverlapTTL = 5 * time.Minute
	defaultSlotTTL    = 5 * time.Minute
	lockOpTimeout     = 5 * time.Second
)

// TaskFunc is the work a scheduled task performs. Tasks should honor ctx:
// Stop cancels it during shutdown, and WithoutOverlapping cancels it with
// cache.ErrLockNotHeld if the distributed overlap lock is lost.
type TaskFunc func(ctx context.Context) error

// Enqueuer pushes a job onto a queue. *jobs.JobManager satisfies it.
type Enqueuer interface {
	Enqueue(job *jobs.Job) error
}

// MissedPolicy decides what happens at startup when one or more scheduled
// ticks fell between a task's last persisted run and the process start time.
type MissedPolicy int

const (
	// MissedSkip skips ticks that occurred while the process was down and waits
	// for the next tick after process start time. This is the default.
	MissedSkip MissedPolicy = iota

	// MissedRunOnce runs the task once at startup if one or more ticks fell in
	// (lastRun, processStartTime], using the most recent missed tick as its
	// OnOneInstance slot so multiple instances restarting together still run it
	// only once.
	MissedRunOnce
)

// TaskStatus is the observable state of a scheduled task, suitable for the ops
// dashboard.
type TaskStatus struct {
	Name      string
	Schedule  string
	LastRun   time.Time
	NextRun   time.Time
	Duration  time.Duration
	Runs      int
	Failures  int
	LastError string
}

// persistedState is stored as JSON in cache.Cache (when configured) so
// missed-run recovery survives restarts and any instance behind a load
// balancer can show cluster-wide run history in /ops.
type persistedState struct {
	LastRun   time.Time     `json:"last_run"`
	Duration  time.Duration `json:"duration"`
	Runs      int           `json:"runs"`
	Failures  int           `json:"failures"`
	LastError string        `json:"last_error,omitempty"`
}

// alignedDelaySchedule wraps robfig/cron's ConstantDelaySchedule (@every) so
// ticks align to multiples of delay since the Unix epoch in UTC rather than
// each instance's start time. That way every instance computes identical
// OnOneInstance slot keys regardless of when it booted.
type alignedDelaySchedule struct {
	delay time.Duration
}

func (s alignedDelaySchedule) Next(t time.Time) time.Time {
	u := t.UTC()
	d := s.delay
	if d < time.Second {
		d = time.Second
	}
	step := d.Nanoseconds()
	rem := u.UnixNano() % step
	if rem < 0 {
		rem += step
	}
	return u.Add(time.Duration(step - rem))
}

// Option configures a Scheduler.
type Option func(*Scheduler)

// WithLocker configures the distributed lock backend used by OnOneInstance and
// WithoutOverlapping.
func WithLocker(l cache.Locker) Option {
	return func(s *Scheduler) { s.locker = l }
}

// WithStore configures the shared cache used to persist task run state across
// restarts and instances.
func WithStore(c cache.Cache) Option {
	return func(s *Scheduler) { s.store = c }
}

// WithCache configures c as the shared state store and, if c implements
// cache.Locker (RedisCache, SQLCache), also as the distributed lock backend.
func WithCache(c cache.Cache) Option {
	return func(s *Scheduler) {
		s.store = c
		if l, ok := c.(cache.Locker); ok {
			s.locker = l
		}
	}
}

// WithEnqueuer configures the job enqueuer used by Dispatch.
func WithEnqueuer(e Enqueuer) Option {
	return func(s *Scheduler) { s.enqueuer = e }
}

// WithSeconds enables 6-field second-precision cron expressions (second,
// minute, hour, dom, month, dow) in addition to descriptors like @every and
// @daily.
func WithSeconds() Option {
	return func(s *Scheduler) { s.withSeconds = true }
}

// WithClock replaces time.Now for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(s *Scheduler) { s.now = now }
}

// WithOverlapTTL sets the default TTL for WithoutOverlapping distributed locks.
// Running tasks automatically extend their lock before expiry; if the lock is
// lost or cannot be extended before expiry, the task context is cancelled.
func WithOverlapTTL(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.overlapTTL = d
		}
	}
}

// WithSlotTTL sets the TTL for OnOneInstance tick-slot locks. Slot locks are
// keyed by (taskName, scheduledUnixSecond), extended while the task runs, and
// left to expire on completion so clock-skewed peers still see the tick as
// claimed.
func WithSlotTTL(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.slotTTL = d
		}
	}
}

// TaskOption configures a single scheduled task.
type TaskOption func(*entry)

// OnOneInstance ensures at most one instance sharing the scheduler's
// cache.Locker executes each scheduled tick. Add returns ErrNoLocker if no
// locker is configured.
func OnOneInstance() TaskOption {
	return func(e *entry) { e.oneInstance = true }
}

// WithoutOverlapping prevents a new run from starting while an earlier run of
// the same task is still executing (in-process, and across instances when a
// cache.Locker is configured). Tasks must honor ctx: if the distributed overlap
// lock is lost or cannot be extended before expiry, ctx is cancelled with
// cache.ErrLockNotHeld.
func WithoutOverlapping() TaskOption {
	return func(e *entry) { e.noOverlap = true }
}

// WithTaskOverlapTTL overrides the overlap lock TTL for one task.
func WithTaskOverlapTTL(d time.Duration) TaskOption {
	return func(e *entry) {
		if d > 0 {
			e.overlapTTL = d
		}
	}
}

// OnMissedRun sets the missed-run policy applied at process start time.
func OnMissedRun(policy MissedPolicy) TaskOption {
	return func(e *entry) { e.missed = policy }
}

type entry struct {
	name        string
	expr        string
	sched       cron.Schedule
	fn          TaskFunc
	oneInstance bool
	noOverlap   bool
	overlapTTL  time.Duration
	missed      MissedPolicy

	nextRun   time.Time
	lastRun   time.Time
	duration  time.Duration
	runs      int
	failures  int
	lastError string
	running   bool
}

// Scheduler coordinates recurring tasks across one or more instances.
type Scheduler struct {
	locker      cache.Locker
	store       cache.Cache
	enqueuer    Enqueuer
	withSeconds bool
	now         func() time.Time
	overlapTTL  time.Duration
	slotTTL     time.Duration

	mu         sync.Mutex
	entries    map[string]*entry
	started    bool
	startedAt  time.Time
	loopCtx    context.Context
	stopLoop   context.CancelFunc
	runCtx     context.Context
	cancelRuns context.CancelFunc
	wake       chan struct{}
	loopDone   chan struct{}
	wg         sync.WaitGroup
}

// New creates a Scheduler with the given options. Call Start to begin running
// scheduled tasks and Stop to shut down gracefully.
func New(opts ...Option) *Scheduler {
	s := &Scheduler{
		entries:    make(map[string]*entry),
		overlapTTL: defaultOverlapTTL,
		slotTTL:    defaultSlotTTL,
		wake:       make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Scheduler) clock() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Scheduler) parseExpr(expr string) (cron.Schedule, error) {
	opts := cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor
	if s.withSeconds {
		opts |= cron.Second
	}
	sched, err := cron.NewParser(opts).Parse(expr)
	if err != nil {
		return nil, err
	}
	// The parser takes a CRON_TZ= or TZ= prefix, but schedules run in UTC. In
	// a zone with summer time, a tick in the hour the clocks go back fires
	// twice, and OnOneInstance cannot stop it: the two ticks are different
	// seconds (#362). Without a prefix the parser leaves time.Local, which
	// Next reads as the zone of the time it is given, UTC.
	if spec, ok := sched.(*cron.SpecSchedule); ok && spec.Location != time.Local && spec.Location != time.UTC {
		return nil, fmt.Errorf("scheduler: %q names the time zone %s, but schedules run in UTC: write the time in UTC and leave out CRON_TZ= or TZ=", expr, spec.Location)
	}
	if cd, ok := sched.(cron.ConstantDelaySchedule); ok {
		return alignedDelaySchedule{delay: cd.Delay}, nil
	}
	return sched, nil
}

// Add registers a named task running fn on the cron expression expr (evaluated
// in UTC). Returns an error on empty name, nil fn, duplicate name, invalid
// expression, or OnOneInstance without a configured cache.Locker.
func (s *Scheduler) Add(name, expr string, fn TaskFunc, opts ...TaskOption) error {
	if name == "" {
		return errors.New("scheduler: task name cannot be empty")
	}
	if fn == nil {
		return errors.New("scheduler: task function cannot be nil")
	}
	sched, err := s.parseExpr(expr)
	if err != nil {
		return fmt.Errorf("scheduler: invalid expression %q for %q: %w", expr, name, err)
	}

	e := &entry{
		name:       name,
		expr:       expr,
		sched:      sched,
		fn:         fn,
		overlapTTL: s.overlapTTL,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	if e.oneInstance && s.locker == nil {
		return fmt.Errorf("%w (task %q)", ErrNoLocker, name)
	}

	// Read persisted state outside s.mu so a slow or down store never stalls
	// other scheduler operations.
	var stored persistedState
	var hasStored bool
	if s.store != nil && e.missed == MissedRunOnce {
		readCtx, readCancel := context.WithTimeout(context.Background(), lockOpTimeout)
		stored, hasStored = loadPersistedState(readCtx, s.store, name)
		readCancel()
	}

	s.mu.Lock()
	if _, exists := s.entries[name]; exists {
		s.mu.Unlock()
		return fmt.Errorf("scheduler: task %q is already registered", name)
	}
	if hasStored {
		applyPersistedState(e, stored)
	}

	started := s.started
	if started {
		e.nextRun = e.sched.Next(s.startedAt)
		if e.missed == MissedRunOnce {
			if slot := findMissedSlot(e.sched, e.lastRun, s.startedAt); !slot.IsZero() {
				s.launchLocked(s.runCtx, e, slot)
			}
		}
	} else {
		e.nextRun = e.sched.Next(s.clock())
	}
	s.entries[name] = e
	s.mu.Unlock()

	if started {
		s.notifyLoop()
	}
	return nil
}

// Dispatch registers a scheduled task that enqueues the job returned by jobFn
// onto the configured Enqueuer instead of executing work inline.
func (s *Scheduler) Dispatch(name, expr string, jobFn func() *jobs.Job, opts ...TaskOption) error {
	if s.enqueuer == nil {
		return fmt.Errorf("%w (task %q)", ErrNoEnqueuer, name)
	}
	if jobFn == nil {
		return errors.New("scheduler: job factory cannot be nil")
	}
	return s.Add(name, expr, func(_ context.Context) error {
		job := jobFn()
		if job == nil {
			return errors.New("scheduler: job factory returned nil")
		}
		return s.enqueuer.Enqueue(job)
	}, opts...)
}

// Remove unschedules a named task. Returns true if the task existed.
func (s *Scheduler) Remove(name string) bool {
	s.mu.Lock()
	_, ok := s.entries[name]
	if ok {
		delete(s.entries, name)
	}
	started := s.started
	s.mu.Unlock()

	if ok && started {
		s.notifyLoop()
	}
	return ok
}

// Start records the process start time, evaluates MissedRunOnce policies using
// that start time as the boundary, and begins scheduling future ticks. Calling
// Start more than once is a no-op.
func (s *Scheduler) Start() {
	// Snapshot task names that need persisted state outside s.mu so reading
	// from a slow or down store never blocks Status, Add or Remove.
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	var names []string
	if s.store != nil {
		for _, e := range s.entries {
			if e.missed == MissedRunOnce {
				names = append(names, e.name)
			}
		}
	}
	s.mu.Unlock()

	loaded := make(map[string]persistedState, len(names))
	if len(names) > 0 {
		readCtx, readCancel := context.WithTimeout(context.Background(), lockOpTimeout)
		for _, name := range names {
			if st, ok := loadPersistedState(readCtx, s.store, name); ok {
				loaded[name] = st
			}
		}
		readCancel()
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.startedAt = s.clock()
	s.loopCtx, s.stopLoop = context.WithCancel(context.Background())
	s.runCtx, s.cancelRuns = context.WithCancel(context.Background())
	s.loopDone = make(chan struct{})

	for _, e := range s.entries {
		if st, ok := loaded[e.name]; ok {
			applyPersistedState(e, st)
		}
		// Process start time is the boundary: missed ticks are <= startedAt,
		// live scheduled ticks are strictly > startedAt.
		e.nextRun = e.sched.Next(s.startedAt)
		if e.missed == MissedRunOnce {
			if slot := findMissedSlot(e.sched, e.lastRun, s.startedAt); !slot.IsZero() {
				s.launchLocked(s.runCtx, e, slot)
			}
		}
	}
	s.mu.Unlock()

	go s.loop()
}

// Stop stops scheduling new ticks, cancels running task contexts so cooperative
// tasks wind down and release their overlap locks promptly, and waits for them
// to exit or ctx to expire. Safe to call before Start or more than once.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	// Clearing started under s.mu before waiting guarantees no further
	// launchLocked / wg.Add can race with wg.Wait below.
	s.started = false
	stopLoop := s.stopLoop
	cancelRuns := s.cancelRuns
	loopDone := s.loopDone
	s.mu.Unlock()

	if stopLoop != nil {
		stopLoop()
	}
	if loopDone != nil {
		<-loopDone
	}
	if cancelRuns != nil {
		cancelRuns()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Status returns the status of every registered task, sorted by name.
// When a shared cache store is configured, cluster-wide run history is merged
// so any instance behind a load balancer shows the latest run.
func (s *Scheduler) Status() []TaskStatus {
	s.mu.Lock()
	out := make([]TaskStatus, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, TaskStatus{
			Name:      e.name,
			Schedule:  e.expr,
			LastRun:   e.lastRun,
			NextRun:   e.nextRun,
			Duration:  e.duration,
			Runs:      e.runs,
			Failures:  e.failures,
			LastError: e.lastError,
		})
	}
	store := s.store
	s.mu.Unlock()

	if store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), lockOpTimeout)
		defer cancel()
		for i := range out {
			if st, ok := loadPersistedState(ctx, store, out[i].Name); ok {
				if st.LastRun.After(out[i].LastRun) {
					out[i].LastRun = st.LastRun
					out[i].Duration = st.Duration
					out[i].Runs = max(out[i].Runs, st.Runs)
					out[i].Failures = max(out[i].Failures, st.Failures)
					out[i].LastError = st.LastError
				}
			}
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Scheduler) notifyLoop() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Scheduler) loop() {
	defer close(s.loopDone)

	for {
		now := s.clock()
		nextWait := s.dispatchDue(now)

		if nextWait < 0 {
			// No tasks scheduled; wait until one is added or Stop is called.
			select {
			case <-s.loopCtx.Done():
				return
			case <-s.wake:
			}
			continue
		}

		timer := time.NewTimer(nextWait)
		select {
		case <-s.loopCtx.Done():
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// dispatchDue advances every entry whose nextRun <= now, launches due tasks
// while holding s.mu so wg.Add never races Stop's wg.Wait, and returns how long
// to sleep until the earliest remaining nextRun (-1 when no entries exist).
func (s *Scheduler) dispatchDue(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.started {
		return -1
	}

	var earliest time.Time
	for _, e := range s.entries {
		if e.nextRun.IsZero() {
			continue
		}
		if !e.nextRun.After(now) {
			// Advance past all elapsed ticks up to now and run once for the
			// latest elapsed slot, so a brief timer stall never triggers a
			// burst of back-to-back runs.
			slot := e.nextRun
			next := e.sched.Next(slot)
			for !next.IsZero() && !next.After(now) {
				slot = next
				next = e.sched.Next(slot)
			}
			e.nextRun = next
			s.launchLocked(s.runCtx, e, slot)
		}
		if !e.nextRun.IsZero() && (earliest.IsZero() || e.nextRun.Before(earliest)) {
			earliest = e.nextRun
		}
	}

	if earliest.IsZero() {
		return -1
	}
	wait := earliest.Sub(now)
	if wait < 0 {
		wait = 0
	}
	return wait
}

func applyPersistedState(e *entry, st persistedState) {
	if st.LastRun.After(e.lastRun) {
		e.lastRun = st.LastRun
		e.duration = st.Duration
		e.runs = max(e.runs, st.Runs)
		e.failures = max(e.failures, st.Failures)
		e.lastError = st.LastError
	}
}

// findMissedSlot returns the most recent scheduled tick in (lastRun, boundary]
// if lastRun is non-zero and before boundary, or zero time otherwise.
func findMissedSlot(sched cron.Schedule, lastRun, boundary time.Time) time.Time {
	if lastRun.IsZero() || !lastRun.Before(boundary) {
		return time.Time{}
	}

	// Cap iterations defensively so a degenerate 1-second schedule after years
	// of downtime cannot spin the startup path.
	const maxScan = 100000
	var lastMissed time.Time
	cur := sched.Next(lastRun)
	for i := 0; i < maxScan && !cur.IsZero() && !cur.After(boundary); i++ {
		lastMissed = cur
		cur = sched.Next(cur)
	}
	return lastMissed
}

// launchLocked starts e for slot; caller must hold s.mu and have verified
// s.started == true.
func (s *Scheduler) launchLocked(ctx context.Context, e *entry, slot time.Time) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.execute(ctx, e, slot)
	}()
}

func (s *Scheduler) execute(ctx context.Context, e *entry, slot time.Time) {
	// 1. OnOneInstance tick-slot lock. Keyed by scheduled Unix second, kept
	// alive while the task runs, and left to expire on completion so a
	// clock-skewed peer still sees this tick as claimed.
	var stopSlotExtend func()
	if e.oneInstance {
		lockCtx, cancel := context.WithTimeout(ctx, lockOpTimeout)
		sent := time.Now()
		slotLock, err := s.locker.Lock(lockCtx, slotLockKey(e.name, slot), s.slotTTL)
		cancel()
		if errors.Is(err, cache.ErrLockNotAcquired) {
			return
		}
		if err != nil {
			slog.Error("scheduler: could not acquire instance lock; skipping tick",
				"task", e.name, "slot", slot.Format(time.RFC3339), "error", err)
			return
		}
		// Keep the slot lock alive if the task outlives slotTTL, and stop
		// extending on exit without releasing it.
		stopSlotExtend = startLockExtender(slotLock, s.slotTTL, sent, e.name, nil)
		defer stopSlotExtend()
	}

	taskCtx, cancelTask := context.WithCancelCause(ctx)
	defer cancelTask(nil)

	// 2. WithoutOverlapping guard (in-process + distributed lock when a locker
	// is configured, extended while the task runs, cancelling taskCtx if the
	// lock is lost or cannot be renewed before expiry, and released on exit).
	var (
		overlapLock *cache.Lock
		stopExtend  func()
	)
	if e.noOverlap {
		s.mu.Lock()
		if e.running {
			s.mu.Unlock()
			return
		}
		e.running = true
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			e.running = false
			s.mu.Unlock()
		}()

		if s.locker != nil {
			ttl := e.overlapTTL
			if ttl <= 0 {
				ttl = defaultOverlapTTL
			}
			lockCtx, cancel := context.WithTimeout(ctx, lockOpTimeout)
			sent := time.Now()
			lk, err := s.locker.Lock(lockCtx, overlapLockKey(e.name), ttl)
			cancel()
			if errors.Is(err, cache.ErrLockNotAcquired) {
				return
			}
			if err != nil {
				slog.Error("scheduler: could not acquire overlap lock; skipping tick",
					"task", e.name, "error", err)
				return
			}
			overlapLock = lk
			stopExtend = startLockExtender(overlapLock, ttl, sent, e.name, cancelTask)
			defer func() {
				stopExtend()
				relCtx, relCancel := context.WithTimeout(context.Background(), lockOpTimeout)
				defer relCancel()
				if err := overlapLock.Release(relCtx); err != nil && !errors.Is(err, cache.ErrLockNotHeld) {
					slog.Warn("scheduler: could not release overlap lock", "task", e.name, "error", err)
				}
			}()
		}
	}

	// 3. Record LastRun BEFORE executing fn so a peer restarting while fn is
	// still in progress sees this slot as already started and does not replay
	// it under MissedRunOnce.
	started := s.clock()
	recordedStart := started
	if !slot.IsZero() && slot.After(recordedStart) {
		recordedStart = slot
	}

	s.mu.Lock()
	store := s.store
	localRuns := e.runs
	localFailures := e.failures
	localLastError := e.lastError
	localLastRun := e.lastRun
	s.mu.Unlock()

	var prev persistedState
	if store != nil {
		readCtx, readCancel := context.WithTimeout(context.Background(), lockOpTimeout)
		var ok bool
		prev, ok = loadPersistedState(readCtx, store, e.name)
		readCancel()

		claimState := prev
		if !ok {
			claimState.Runs = localRuns
			claimState.Failures = localFailures
			claimState.LastError = localLastError
			claimState.LastRun = localLastRun
		} else {
			claimState.Runs = max(claimState.Runs, localRuns)
			claimState.Failures = max(claimState.Failures, localFailures)
			if localLastRun.After(claimState.LastRun) {
				claimState.LastRun = localLastRun
			}
		}
		if recordedStart.After(claimState.LastRun) {
			claimState.LastRun = recordedStart
		}
		saveCtx, saveCancel := context.WithTimeout(context.Background(), lockOpTimeout)
		if err := savePersistedState(saveCtx, store, e.name, claimState); err != nil {
			slog.Warn("scheduler: could not persist task start state", "task", e.name, "error", err)
		}
		saveCancel()
	}

	s.mu.Lock()
	// Never let a slow earlier run finishing after a faster later run move
	// LastRun backwards in memory or in the shared store.
	if prev.LastRun.After(e.lastRun) {
		e.lastRun = prev.LastRun
	}
	if recordedStart.After(e.lastRun) {
		e.lastRun = recordedStart
	}
	s.mu.Unlock()

	// 4. Execute task, recovering panics and recording metrics & shared state.
	var runErr error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				runErr = fmt.Errorf("panic: %v", rec)
			}
		}()
		runErr = e.fn(taskCtx)
	}()
	dur := s.clock().Sub(started)
	if dur < 0 {
		dur = 0
	}

	if runErr != nil {
		slog.Error("scheduler: task failed", "task", e.name, "duration", dur.String(), "error", runErr)
	}

	if store != nil {
		readCtx, readCancel := context.WithTimeout(context.Background(), lockOpTimeout)
		if latest, ok := loadPersistedState(readCtx, store, e.name); ok {
			prev = latest
		}
		readCancel()
	}

	s.mu.Lock()
	// Never let a slow earlier run finishing after a faster later run move
	// LastRun backwards in memory or in the shared store.
	if prev.LastRun.After(e.lastRun) {
		e.lastRun = prev.LastRun
	}
	if recordedStart.After(e.lastRun) {
		e.lastRun = recordedStart
	}
	e.duration = dur
	e.runs = max(e.runs, prev.Runs) + 1
	if runErr != nil {
		e.failures = max(e.failures, prev.Failures) + 1
		e.lastError = runErr.Error()
	} else {
		e.failures = max(e.failures, prev.Failures)
		e.lastError = ""
	}
	st := persistedState{
		LastRun:   e.lastRun,
		Duration:  e.duration,
		Runs:      e.runs,
		Failures:  e.failures,
		LastError: e.lastError,
	}
	s.mu.Unlock()

	if store != nil {
		saveCtx, saveCancel := context.WithTimeout(context.Background(), lockOpTimeout)
		defer saveCancel()
		if err := savePersistedState(saveCtx, store, e.name, st); err != nil {
			slog.Warn("scheduler: could not persist task state", "task", e.name, "error", err)
		}
	}
}

// startLockExtender renews lk every ttl/3 while the task runs. When onLost is
// non-nil (for WithoutOverlapping locks), losing the lock or failing to renew
// it before the safety margin expires cancels the task context with
// cache.ErrLockNotHeld so the task stops before another instance can take over.
//
// sent is when Lock was called, which is when the store started counting the
// lock's TTL down. The extender used to date the lock from when Lock returned
// and wait a full ttl/3 from there, so a Lock answered late (one slow round
// trip under load) had its first Extend arrive after the real expiry: another
// instance took the WithoutOverlapping lock and ran the task beside this one,
// and the safety margin was counted from the wrong moment too (#292).
func startLockExtender(lk *cache.Lock, ttl time.Duration, sent time.Time, taskName string, onLost context.CancelCauseFunc) func() {
	every := ttl / 3
	if every <= 0 {
		return func() {}
	}
	margin := min(ttl/6, 5*time.Second)
	retryDelay := max(every/4, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)

		confirmed := sent
		wait := max(0, time.Until(confirmed.Add(every)))

		for {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			giveUpAt := confirmed.Add(ttl - margin)
			remaining := time.Until(giveUpAt)
			if remaining <= 0 {
				if onLost != nil {
					slog.Error("scheduler: could not extend overlap lock; cancelling task",
						"task", taskName, "error", context.DeadlineExceeded)
					onLost(fmt.Errorf("%w: could not extend overlap lock: %v", cache.ErrLockNotHeld, context.DeadlineExceeded))
				}
				return
			}

			attemptStart := time.Now()
			extCtx, extCancel := context.WithTimeout(ctx, min(remaining, lockOpTimeout))
			err := lk.Extend(extCtx, ttl)
			extCancel()

			if ctx.Err() != nil {
				return
			}

			switch {
			case err == nil:
				confirmed = attemptStart
				wait = max(0, time.Until(confirmed.Add(every)))

			case errors.Is(err, cache.ErrLockNotHeld):
				slog.Warn("scheduler: lost distributed lock", "task", taskName)
				if onLost != nil {
					onLost(cache.ErrLockNotHeld)
				}
				return

			case !time.Now().Before(giveUpAt):
				slog.Error("scheduler: could not extend distributed lock before expiry",
					"task", taskName, "error", err)
				if onLost != nil {
					onLost(fmt.Errorf("%w: could not extend overlap lock: %v", cache.ErrLockNotHeld, err))
				}
				return

			default:
				slog.Warn("scheduler: could not extend distributed lock, will try again",
					"task", taskName, "error", err)
				wait = max(0, min(retryDelay, time.Until(giveUpAt)))
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func slotLockKey(name string, slot time.Time) string {
	return fmt.Sprintf("tjo:sched:slot:%s:%d", name, slot.UTC().Unix())
}

func overlapLockKey(name string) string {
	return fmt.Sprintf("tjo:sched:overlap:%s", name)
}

func stateKey(name string) string {
	return fmt.Sprintf("tjo:sched:state:%s", name)
}

func savePersistedState(ctx context.Context, store cache.Cache, name string, st persistedState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return store.Set(ctx, stateKey(name), string(b))
}

func loadPersistedState(ctx context.Context, store cache.Cache, name string) (persistedState, bool) {
	raw, err := cache.GetTyped[string](ctx, store, stateKey(name))
	if err != nil || raw == "" {
		return persistedState{}, false
	}
	var st persistedState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return persistedState{}, false
	}
	return st, true
}
