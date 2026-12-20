package gdpr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/jobs"
)

// The job types Jobs registers.
const (
	JobExport = "gdpr.export"
	JobErase  = "gdpr.erase"
)

// DefaultLease is how long a running request is left to the worker that
// claimed it before another delivery may take it over.
const DefaultLease = 15 * time.Minute

// Enqueuer is what Request needs of a job manager. Request leaves the job's
// queue empty, so a *jobs.JobManager puts it on its DefaultQueue.
type Enqueuer interface {
	Enqueue(job *jobs.Job) error
}

// HandlerRegistry is what Register needs of a job manager.
type HandlerRegistry interface {
	RegisterHandlerFunc(jobType string, handler jobs.JobHandlerFunc)
}

// Jobs runs export and erasure requests as jobs. A job's payload is the
// request's ID and nothing else, so no personal data sits in the job queue.
type Jobs struct {
	Registry *Registry
	Requests *Requests

	// Storage is where exports are written, under Folder (default
	// "gdpr-exports") as <request ID>.zip. Hand the person a link with
	// filesystems.TemporaryURLs. A retry overwrites the same key.
	Storage filesystems.FS
	Folder  string

	// Resolve gives the subject for a request's subject ID when its job
	// runs, such as the user's current email; nil is the ID alone. It is
	// asked at run time so the request row never holds more than the ID.
	Resolve func(ctx context.Context, subjectID string) (Subject, error)

	// Lease is DefaultLease when zero.
	Lease time.Duration
}

// Register registers the export and erase handlers.
func (j *Jobs) Register(r HandlerRegistry) {
	r.RegisterHandlerFunc(JobExport, j.Handle)
	r.RegisterHandlerFunc(JobErase, j.Handle)
}

// Request records a request of kind (KindExport or KindErase) for
// subjectID and enqueues its job. It returns the request's ID.
func (j *Jobs) Request(ctx context.Context, q Enqueuer, kind, subjectID string) (string, error) {
	jobType := map[string]string{KindExport: JobExport, KindErase: JobErase}[kind]
	if jobType == "" {
		return "", fmt.Errorf("gdpr: %q is not a kind of request", kind)
	}
	if subjectID == "" {
		return "", errors.New("gdpr: a request needs a subject ID")
	}
	id, err := j.Requests.create(ctx, kind, subjectID)
	if err != nil {
		return "", fmt.Errorf("gdpr: request: %w", err)
	}
	if err := q.Enqueue(jobs.NewJob(jobType, "", map[string]any{"request_id": id})); err != nil {
		// The row says so, rather than waiting for a job that never comes.
		record, cancel := outcomeContext(ctx)
		defer cancel()
		if recErr := j.Requests.notQueued(record, id, fmt.Errorf("enqueue: %w", err)); recErr != nil {
			err = errors.Join(err, recErr)
		}
		return "", fmt.Errorf("gdpr: request: %w", err)
	}
	return id, nil
}

// Handle runs a gdpr.export or gdpr.erase job. A delivery that does not
// claim the request (it is done, or another delivery has it) does nothing.
func (j *Jobs) Handle(ctx context.Context, job *jobs.Job) error {
	kind := map[string]string{JobExport: KindExport, JobErase: KindErase}[job.Type]
	id, _ := job.Payload["request_id"].(string)
	if kind == "" || id == "" {
		return fmt.Errorf("gdpr: job %s has no request", job.Type)
	}
	lease := j.Lease
	if lease <= 0 {
		lease = DefaultLease
	}
	claim, claimed, err := j.Requests.claim(ctx, id, kind, lease)
	if err != nil || !claimed {
		return err
	}
	key, runErr := j.run(ctx, id, kind)
	// The outcome is recorded even if the worker is being stopped: an
	// export already stored with no row saying so would be stored twice.
	record, cancel := outcomeContext(ctx)
	defer cancel()
	if err := j.Requests.finish(record, id, claim, key, runErr); err != nil {
		return errors.Join(runErr, fmt.Errorf("gdpr: record request %s: %w", id, err))
	}
	return runErr
}

// outcomeContext is for recording an outcome: not cancelled with the
// worker's context, and bounded.
func outcomeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}

func (j *Jobs) run(ctx context.Context, id, kind string) (string, error) {
	ctx = subjectContext(ctx)
	r, err := j.Requests.Get(ctx, id)
	if err != nil {
		return "", err
	}
	s := Subject{ID: r.SubjectID}
	if j.Resolve != nil {
		if s, err = j.Resolve(ctx, r.SubjectID); err != nil {
			return "", fmt.Errorf("gdpr: resolve subject: %w", err)
		}
		s.ID = r.SubjectID
	}
	if kind == KindErase {
		return "", j.Registry.Erase(withRequest(ctx, id), s)
	}
	return j.export(ctx, id, s)
}

func (j *Jobs) export(ctx context.Context, id string, s Subject) (string, error) {
	if j.Storage == nil {
		return "", errors.New("gdpr: Jobs has no Storage for exports")
	}
	dir, err := os.MkdirTemp("", "tjo-gdpr-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, id+".zip")
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	err = j.Registry.Export(ctx, s, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	folder := j.Folder
	if folder == "" {
		folder = "gdpr-exports"
	}
	if err := j.Storage.Put(ctx, file, folder); err != nil {
		return "", fmt.Errorf("gdpr: store export: %w", err)
	}
	return path.Join(folder, id+".zip"), nil
}
