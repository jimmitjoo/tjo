package gdpr_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/tenant"
)

// Fail-first regression (#603): a tenanted admin panel marks its default Audit
// as TenantOwned(), and gdpr.Jobs runs with an unscoped worker context.
// Exporting and erasing a subject via gdpr.Jobs, gdpr.Registry, or
// gdpr.Activity directly must succeed across every tenant when ctx has no
// tenant scope, while still respecting an explicit single-tenant ctx.
func TestGDPRJobsAndRegistryCoverTenantOwnedActivityAcrossTenants(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)
		driver := appDialect(e.Kind)

		scope := database.TenantScope{Column: "tenant_id", Tables: []string{"articles"}}
		panel := admin.New(admin.Config{
			DB:         db,
			Driver:     driver,
			Authorizer: admin.AllowAll,
			Tenancy:    &scope,
			TenantMode: admin.RequestTenant,
		})
		audit := panel.Audit()
		if err := audit.Migrate(ctx); err != nil {
			t.Fatalf("audit.Migrate: %v", err)
		}

		ctxA := tenant.With(ctx, "acme")
		ctxB := tenant.With(ctx, "beta")

		// Record entries for subject 7 across both acme and beta (both as actor and as subject).
		if err := audit.Record(ctxA, admin.Entry{
			Actor: "7", Action: admin.ActionUpdate, Resource: "orders", RecordID: "101",
			Changes: map[string]any{"status": []any{"open", "acme-paid"}},
		}); err != nil {
			t.Fatalf("record acme by actor: %v", err)
		}
		if err := audit.Record(ctxB, admin.Entry{
			Actor: "ada@example.com", Action: admin.ActionUpdate, Resource: "orders", RecordID: "202",
			Changes: map[string]any{"status": []any{"open", "beta-paid"}},
		}); err != nil {
			t.Fatalf("record beta by actor: %v", err)
		}
		if err := audit.Record(ctxA, admin.Entry{
			Actor: "99", Action: admin.ActionUpdate, Resource: "users", RecordID: "7",
			Changes: map[string]any{"email": []any{"old@acme", "ada-acme@example.com"}},
		}); err != nil {
			t.Fatalf("record acme about subject: %v", err)
		}
		if err := audit.Record(ctxB, admin.Entry{
			Actor: "99", Action: admin.ActionUpdate, Resource: "users", RecordID: "7",
			Changes: map[string]any{"email": []any{"old@beta", "ada-beta@example.com"}},
		}); err != nil {
			t.Fatalf("record beta about subject: %v", err)
		}

		src := gdpr.Activity(audit, "users")
		reg := gdpr.NewRegistry()
		if err := reg.Register(src); err != nil {
			t.Fatalf("Register: %v", err)
		}

		ada := gdpr.Subject{ID: "7", Email: "ada@example.com"}

		// Direct source Export with unscoped ctx covers both tenants.
		directOut, err := src.Export(ctx, ada)
		if err != nil {
			t.Fatalf("direct src.Export(unscoped): %v", err)
		}
		directJSON, _ := json.Marshal(directOut)
		for _, want := range []string{"acme-paid", "beta-paid", "ada-acme@example.com", "ada-beta@example.com"} {
			if !strings.Contains(string(directJSON), want) {
				t.Errorf("direct src.Export missing %q: %s", want, directJSON)
			}
		}

		// Explicit single-tenant ctx on Registry.Export is preserved (acme only).
		var singleBuf bytes.Buffer
		if err := reg.Export(ctxA, ada, &singleBuf); err != nil {
			t.Fatalf("reg.Export(ctxA): %v", err)
		}
		singleActivity := readZipFile(t, singleBuf.Bytes(), "activity.json")
		if !strings.Contains(singleActivity, "acme-paid") || strings.Contains(singleActivity, "beta-paid") {
			t.Errorf("reg.Export(ctxA) should include only acme: %s", singleActivity)
		}

		// Full gdpr.Jobs Export + Erase through the worker's unscoped context.
		reqs, err := gdpr.NewRequests(db, dialects[e.Kind])
		if err != nil {
			t.Fatalf("NewRequests: %v", err)
		}
		if err := reqs.Migrate(ctx); err != nil {
			t.Fatalf("reqs.Migrate: %v", err)
		}
		store := memfs.New()
		g := &gdpr.Jobs{
			Registry: reg,
			Requests: reqs,
			Storage:  store,
			Resolve: func(ctx context.Context, id string) (gdpr.Subject, error) {
				return gdpr.Subject{ID: id, Email: "ada@example.com"}, nil
			},
		}
		var queued []*jobs.Job
		q := enqueueFunc(func(j *jobs.Job) error {
			queued = append(queued, j)
			return nil
		})

		exportID, err := g.Request(ctx, q, gdpr.KindExport, "7")
		if err != nil {
			t.Fatalf("Request(export): %v", err)
		}
		if err := g.Handle(ctx, queued[len(queued)-1]); err != nil {
			t.Fatalf("Handle(export) with unscoped worker ctx: %v", err)
		}
		exportReq, err := reqs.Get(ctx, exportID)
		if err != nil || exportReq.Status != gdpr.StatusDone {
			t.Fatalf("export request = %+v, %v", exportReq, err)
		}
		zipBytes := store.File(exportReq.ExportKey)
		jobActivity := readZipFile(t, zipBytes, "activity.json")
		for _, want := range []string{"acme-paid", "beta-paid", "ada-acme@example.com", "ada-beta@example.com"} {
			if !strings.Contains(jobActivity, want) {
				t.Errorf("gdpr.Jobs export missing %q: %s", want, jobActivity)
			}
		}

		eraseID, err := g.Request(ctx, q, gdpr.KindErase, "7")
		if err != nil {
			t.Fatalf("Request(erase): %v", err)
		}
		if err := g.Handle(ctx, queued[len(queued)-1]); err != nil {
			t.Fatalf("Handle(erase) with unscoped worker ctx: %v", err)
		}
		eraseReq, err := reqs.Get(ctx, eraseID)
		if err != nil || eraseReq.Status != gdpr.StatusDone {
			t.Fatalf("erase request = %+v, %v", eraseReq, err)
		}

		allCtx := tenant.All(ctx, "verify-erasure")
		for _, who := range []string{"7", "ada@example.com"} {
			if left, err := audit.ByActor(allCtx, who); err != nil || len(left) != 0 {
				t.Errorf("entries still attributed to %q after erase: %+v, %v", who, left, err)
			}
		}
		pseudo := "erased:" + eraseID
		if kept, err := audit.ByActor(allCtx, pseudo); err != nil || len(kept) != 2 {
			t.Errorf("pseudonymized entries = %+v, %v; want 2 (acme + beta)", kept, err)
		}
		about, err := audit.About(allCtx, "users", "7")
		if err != nil || len(about) != 2 {
			t.Fatalf("About(users, 7) = %+v, %v; want 2", about, err)
		}
		for _, entry := range about {
			if entry.Changes != nil {
				t.Errorf("entry about user 7 in tenant %q still has unredacted changes: %+v", entry.Tenant, entry.Changes)
			}
		}

		// Sanity: unscoped direct read on audit itself still fails closed with activity.ErrNoTenant.
		if _, err := audit.ByActor(ctx, pseudo); err == nil || !strings.Contains(err.Error(), activity.ErrNoTenant.Error()) {
			t.Errorf("direct audit.ByActor(unscoped) = %v, want ErrNoTenant", err)
		}
	})
}

type enqueueFunc func(*jobs.Job) error

func (f enqueueFunc) Enqueue(j *jobs.Job) error { return f(j) }

func readZipFile(t *testing.T, data []byte, name string) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatalf("open %s: %v", name, err)
			}
			b, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			return string(b)
		}
	}
	t.Fatalf("%s not found in zip", name)
	return ""
}
