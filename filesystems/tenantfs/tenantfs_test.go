package tenantfs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/filesystems/tenantfs"
	"github.com/jimmitjoo/tjo/tenant"
)

func ctxFor(id string) context.Context { return tenant.With(context.Background(), id) }

func file(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func listed(t *testing.T, fs filesystems.FS, ctx context.Context, prefix string) []string {
	t.Helper()
	ls, err := fs.List(ctx, prefix)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, l := range ls {
		out = append(out, l.Key)
	}
	return out
}

func TestFilesAreUnderTheTenant(t *testing.T) {
	inner := memfs.New()
	fs := tenantfs.New(inner)
	org1, org2, org10 := ctxFor("org_1"), ctxFor("org_2"), ctxFor("org_10")
	if err := fs.Put(org1, file(t, "a.pdf"), "invoices"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Put(org10, file(t, "b.pdf"), ""); err != nil {
		t.Fatal(err)
	}
	if got := inner.Keys(); !slices.Equal(got, []string{"tenants/org_1/invoices/a.pdf", "tenants/org_10/b.pdf"}) {
		t.Errorf("stored %v", got)
	}
	// Keys are the tenant's own: what List gives, Get and Delete take.
	if got := listed(t, fs, org1, ""); !slices.Equal(got, []string{"invoices/a.pdf"}) {
		t.Errorf("org_1 lists %v", got)
	}
	if got := listed(t, fs, org1, "inv"); !slices.Equal(got, []string{"invoices/a.pdf"}) {
		t.Errorf("org_1 lists inv: %v", got)
	}
	if got := listed(t, fs, org2, ""); len(got) != 0 {
		t.Errorf("org_2 lists %v", got)
	}
	dst := t.TempDir()
	if err := fs.Get(org1, dst, "invoices/a.pdf"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Get(org2, dst, "invoices/a.pdf"); err == nil {
		t.Error("org_2 read org_1's file")
	}
	if err := fs.Delete(org2, []string{"invoices/a.pdf"}); err != nil {
		t.Fatal(err)
	}
	if inner.File("tenants/org_1/invoices/a.pdf") == nil {
		t.Error("org_2's Delete removed org_1's file")
	}
	if err := fs.Delete(org1, []string{"invoices/a.pdf"}); err != nil {
		t.Fatal(err)
	}
	if inner.File("tenants/org_1/invoices/a.pdf") != nil {
		t.Error("org_1's Delete kept its file")
	}
}

func TestPathsCannotLeaveTheTenant(t *testing.T) {
	inner := memfs.New()
	fs := tenantfs.New(inner)
	org1 := ctxFor("org_1")
	if err := fs.Put(ctxFor("org_2"), file(t, "x.pdf"), "invoices"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"..", "../org_2", "invoices/../../org_2", "/invoices", `invoices\..\..\org_2`, "a/../..", "./../org_2"} {
		if err := fs.Put(org1, file(t, "y.pdf"), p); !errors.Is(err, tenantfs.ErrPath) {
			t.Errorf("Put folder %q: %v", p, err)
		}
		if err := fs.Get(org1, t.TempDir(), p+"/x.pdf"); !errors.Is(err, tenantfs.ErrPath) {
			t.Errorf("Get %q: %v", p, err)
		}
		if _, err := fs.List(org1, p); !errors.Is(err, tenantfs.ErrPath) {
			t.Errorf("List %q: %v", p, err)
		}
		if err := fs.Delete(org1, []string{"ok.pdf", p + "/x.pdf"}); !errors.Is(err, tenantfs.ErrPath) {
			t.Errorf("Delete %q: %v", p, err)
		}
	}
	if inner.File("tenants/org_2/invoices/x.pdf") == nil {
		t.Error("org_1 reached org_2's file")
	}
	// A file name cannot climb either: Put keeps only its base name.
	if err := fs.Put(org1, file(t, "z.pdf"), "a/./b"); err != nil {
		t.Fatal(err)
	}
	if inner.File("tenants/org_1/a/b/z.pdf") == nil && inner.File("tenants/org_1/a/./b/z.pdf") == nil {
		t.Errorf("stored %v", inner.Keys())
	}
}

func TestWithoutATenantNoFileIsReached(t *testing.T) {
	fs := tenantfs.New(memfs.New())
	src := file(t, "a.pdf")
	for name, ctx := range map[string]context.Context{
		"none":    context.Background(),
		"invalid": tenant.With(context.Background(), "../x"),
		"all":     tenant.All(context.Background(), "report"),
		"dot":     tenant.With(context.Background(), "."),
	} {
		if err := fs.Put(ctx, src, ""); !errors.Is(err, tenantfs.ErrNoTenant) {
			t.Errorf("%s Put: %v", name, err)
		}
		if err := fs.Get(ctx, t.TempDir(), "a.pdf"); !errors.Is(err, tenantfs.ErrNoTenant) {
			t.Errorf("%s Get: %v", name, err)
		}
		if _, err := fs.List(ctx, ""); !errors.Is(err, tenantfs.ErrNoTenant) {
			t.Errorf("%s List: %v", name, err)
		}
		if err := fs.Delete(ctx, []string{"a.pdf"}); !errors.Is(err, tenantfs.ErrNoTenant) {
			t.Errorf("%s Delete: %v", name, err)
		}
	}
}

// bare is a filesystems.FS with no optional methods.
type bare struct{ filesystems.FS }

type urls struct{ *memfs.FS }

func (urls) TemporaryURL(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://files.example/" + key, nil
}

// The wrapper has PutExclusive and TemporaryURL when, and only when, the
// filesystem it wraps has them, so a caller's type check still tells.
func TestOptionalMethodsFollowTheInnerFilesystem(t *testing.T) {
	type exclusive interface {
		PutExclusive(ctx context.Context, fileName, folder string) error
	}
	if _, ok := tenantfs.New(bare{memfs.New()}).(exclusive); ok {
		t.Error("bare: PutExclusive")
	}
	if _, ok := tenantfs.New(bare{memfs.New()}).(filesystems.TemporaryURLs); ok {
		t.Error("bare: TemporaryURL")
	}
	inner := memfs.New()
	ex, ok := tenantfs.New(inner).(exclusive)
	if !ok {
		t.Fatal("memfs: no PutExclusive")
	}
	if err := ex.PutExclusive(ctxFor("org_1"), file(t, "a.pdf"), "x"); err != nil || inner.File("tenants/org_1/x/a.pdf") == nil {
		t.Errorf("PutExclusive: %v %v", err, inner.Keys())
	}
	if err := ex.PutExclusive(ctxFor("org_1"), file(t, "a.pdf"), "../org_2"); !errors.Is(err, tenantfs.ErrPath) {
		t.Errorf("PutExclusive climbs: %v", err)
	}
	u, ok := tenantfs.New(urls{memfs.New()}).(filesystems.TemporaryURLs)
	if !ok {
		t.Fatal("urls: no TemporaryURL")
	}
	if got, err := u.TemporaryURL(ctxFor("org_1"), "x/a.pdf", time.Minute); err != nil || got != "https://files.example/tenants/org_1/x/a.pdf" {
		t.Errorf("TemporaryURL %q %v", got, err)
	}
	if _, err := u.TemporaryURL(context.Background(), "x/a.pdf", time.Minute); !errors.Is(err, tenantfs.ErrNoTenant) {
		t.Errorf("TemporaryURL without a tenant: %v", err)
	}
	if _, err := u.TemporaryURL(ctxFor("org_1"), "../org_2/a.pdf", time.Minute); !errors.Is(err, tenantfs.ErrPath) {
		t.Errorf("TemporaryURL climbs: %v", err)
	}
}

// loose is a backend whose List returns more than the prefix asked for.
type loose struct{ *memfs.FS }

func (l loose) List(ctx context.Context, _ string) ([]filesystems.Listing, error) {
	return l.FS.List(ctx, "")
}

// List never hands back another tenant's file, whatever the backend returns.
func TestListKeepsOnlyTheTenantsFiles(t *testing.T) {
	inner := memfs.New()
	fs := tenantfs.New(loose{inner})
	if err := fs.Put(ctxFor("org_2"), file(t, "b.pdf"), ""); err != nil {
		t.Fatal(err)
	}
	if err := fs.Put(ctxFor("org_1"), file(t, "a.pdf"), ""); err != nil {
		t.Fatal(err)
	}
	if got := listed(t, fs, ctxFor("org_1"), ""); !slices.Equal(got, []string{"a.pdf"}) {
		t.Errorf("org_1 lists %v", got)
	}
}
