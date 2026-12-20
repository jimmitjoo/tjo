package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/jimmitjoo/tjo/tenant"
)

// ErrInvalidTenant is returned by an enqueue whose Job.Tenant is not a valid
// tenant ID (tenant.Valid).
var ErrInvalidTenant = errors.New("jobs: invalid tenant ID")

// ErrTenantMismatch is returned by an enqueue whose Job.Tenant is another
// tenant than the one in its context: a request does not enqueue work for
// another tenant by accident.
var ErrTenantMismatch = errors.New("jobs: the job names another tenant than the one in scope")

// WithTenant runs the job for tenant id (#171): its handler's context is
// scoped to id with tenant.With. An enqueue with a context, such as
// EnqueueTx, PushTx or a batch's Dispatch, sets it from the context's
// tenant when the job sets none.
func (j *Job) WithTenant(id string) *Job {
	j.Tenant = id
	return j
}

// stampTenant is the check every enqueue makes: a job's own tenant must be a
// valid ID and, under a tenant, that tenant; a job with none takes ctx's.
// Under tenant.All a job gets none, and its handler says tenant.All itself.
func stampTenant(ctx context.Context, job *Job) error {
	if job.Tenant != "" && !tenant.Valid(job.Tenant) {
		return fmt.Errorf("%w: %q", ErrInvalidTenant, job.Tenant)
	}
	id, ok := tenant.From(ctx)
	switch {
	case !ok:
	case job.Tenant == "":
		job.Tenant = id
	case job.Tenant != id:
		return fmt.Errorf("%w: job %s names %q", ErrTenantMismatch, job.Type, job.Tenant)
	}
	return nil
}
