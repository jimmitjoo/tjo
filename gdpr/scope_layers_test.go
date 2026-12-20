package gdpr_test

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/tenant"
)

// scope is what tenant.Scope said in one call.
type scope struct {
	id  string
	all bool
}

func scopeOf(ctx context.Context) scope {
	id, all, _ := tenant.Scope(ctx)
	return scope{id, all}
}

// scopeSource is a source of an application's own that records the tenant
// scope it is called with, as a gdpr.NewTable on a tenant-owned table would
// depend on.
type scopeSource struct {
	mu   sync.Mutex
	seen map[string]scope // "export" and "erase"
}

func (s *scopeSource) Name() string { return "scoped" }

func (s *scopeSource) record(call string, ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]scope{}
	}
	s.seen[call] = scopeOf(ctx)
}

func (s *scopeSource) Export(ctx context.Context, _ gdpr.Subject) (any, error) {
	s.record("export", ctx)
	return map[string]string{}, nil
}

func (s *scopeSource) Erase(ctx context.Context, _ gdpr.Subject) error {
	s.record("erase", ctx)
	return nil
}

func (s *scopeSource) saw(call string) scope {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[call]
}

// Registry.Export and Registry.Erase give every source the scope of a data
// subject's request: every tenant, unless the caller already chose one
// tenant or all of them. gdpr.Activity adds it again by itself, so only a
// source of the application's own shows that Registry does (#603).
func TestRegistryGivesEverySourceTheSubjectsScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want scope
	}{
		{"no scope on the context", context.Background(), scope{all: true}},
		{"one tenant chosen", tenant.With(context.Background(), "acme"), scope{id: "acme"}},
		{"all tenants chosen", tenant.All(context.Background(), "test"), scope{all: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &scopeSource{}
			reg := gdpr.NewRegistry()
			if err := reg.Register(src); err != nil {
				t.Fatal(err)
			}
			if err := reg.Export(tc.ctx, gdpr.Subject{ID: "42"}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if err := reg.Erase(tc.ctx, gdpr.Subject{ID: "42"}); err != nil {
				t.Fatal(err)
			}
			for _, call := range []string{"export", "erase"} {
				if got := src.saw(call); got != tc.want {
					t.Errorf("%s saw %+v, want %+v", call, got, tc.want)
				}
			}
		})
	}
}

// A request run as a job has every tenant in scope from the start: the
// application's Resolve sees it, and so does a source of its own, through
// export and erasure alike (#603).
func TestJobsRunARequestInTheSubjectsScope(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		src := &scopeSource{}
		reg := gdpr.NewRegistry()
		if err := reg.Register(src); err != nil {
			t.Fatal(err)
		}
		var resolved []scope
		s.jobs.Registry = reg
		s.jobs.Resolve = func(ctx context.Context, id string) (gdpr.Subject, error) {
			resolved = append(resolved, scopeOf(ctx))
			return gdpr.Subject{ID: id}, nil
		}
		ctx := context.Background()
		for _, kind := range []string{gdpr.KindExport, gdpr.KindErase} {
			if _, err := s.jobs.Request(ctx, s.q, kind, "42"); err != nil {
				t.Fatal(err)
			}
			if err := s.q.run(t); err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
		}
		all := scope{all: true}
		if len(resolved) != 2 || resolved[0] != all || resolved[1] != all {
			t.Errorf("Resolve saw %+v, want every tenant for both requests", resolved)
		}
		for _, call := range []string{"export", "erase"} {
			if got := src.saw(call); got != all {
				t.Errorf("the source's %s saw %+v, want every tenant", call, got)
			}
		}
	})
}
