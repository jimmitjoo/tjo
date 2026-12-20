package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareSnapshotsDetectsBreakingAndCompatibleChanges(t *testing.T) {
	base := APISnapshot{
		Module: "example.com/app",
		Packages: []PackageSnapshot{
			{
				ImportPath: "example.com/app",
				Symbols: []ExportSymbol{
					{Kind: "func", Name: "Keep", Signature: "func(int) error"},
					{Kind: "func", Name: "Removed", Signature: "func()"},
					{Kind: "func", Name: "Changed", Signature: "func(string) bool"},
					{Kind: "type", Name: "Cfg", Signature: "struct{Host string; Port int}"},
					{Kind: "field", Name: "Cfg.Host", Signature: "string"},
					{Kind: "field", Name: "Cfg.Port", Signature: "int"},
					{Kind: "type", Name: "Store", Signature: "interface{Get(string) error}"},
					{Kind: "interface_method", Name: "Store.Get", Signature: "func(string) error"},
				},
			},
		},
	}

	curr := APISnapshot{
		Module: "example.com/app",
		Packages: []PackageSnapshot{
			{
				ImportPath: "example.com/app",
				Symbols: []ExportSymbol{
					{Kind: "func", Name: "Keep", Signature: "func(int) error"},
					{Kind: "func", Name: "Changed", Signature: "func(string) error"},
					{Kind: "func", Name: "Added", Signature: "func() string"},
					{Kind: "type", Name: "Cfg", Signature: "struct{Host string; TLS bool}"},
					{Kind: "field", Name: "Cfg.Host", Signature: "string"},
					{Kind: "field", Name: "Cfg.TLS", Signature: "bool"},
					{Kind: "type", Name: "Store", Signature: "interface{Get(string) error; Put(string) error}"},
					{Kind: "interface_method", Name: "Store.Get", Signature: "func(string) error"},
					{Kind: "interface_method", Name: "Store.Put", Signature: "func(string) error"},
				},
			},
		},
	}

	diff := CompareSnapshots(base, curr)

	wantBreaking := []string{"Removed", "Changed", "Cfg.Port", "Store.Put"}
	if len(diff.Breaking) != len(wantBreaking) {
		t.Fatalf("Breaking = %+v, want %d items (%v)", diff.Breaking, len(wantBreaking), wantBreaking)
	}
	gotBreak := make(map[string]bool)
	for _, b := range diff.Breaking {
		gotBreak[b.Symbol] = true
	}
	for _, sym := range wantBreaking {
		if !gotBreak[sym] {
			t.Errorf("missing expected breaking change for %q in %+v", sym, diff.Breaking)
		}
	}

	wantCompat := []string{"Added", "Cfg.TLS"}
	if len(diff.Compatible) != len(wantCompat) {
		t.Fatalf("Compatible = %+v, want %d items (%v)", diff.Compatible, len(wantCompat), wantCompat)
	}
}

func TestCollectAndAuditSyntheticModule(t *testing.T) {
	dir := t.TempDir()
	goMod := "module example.com/sample\n\ngo 1.26.0\n"
	src := `package sample

import (
	"context"
	"database/sql"
	"log/slog"
)

type Service struct {
	DB     *sql.DB
	Logger *slog.Logger
	Name   string
}

// Legacy prints a log line.
// Deprecated: use Logger.Info instead.
func (s *Service) Legacy(msg string) {}

// Delete removes a record and swallows errors behind a bool.
func (s *Service) Delete(id string) bool { return false }

// Fetch loads a row without taking context.Context first.
func (s *Service) Fetch(db *sql.DB, id string) error { return nil }

// FetchWithCtx takes context.Context first and should not be flagged.
func (s *Service) FetchWithCtx(ctx context.Context, db *sql.DB, id string) error { return nil }
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	snap, err := CollectSnapshot(dir)
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	if len(snap.Packages) != 1 || snap.Packages[0].ImportPath != "example.com/sample" {
		t.Fatalf("unexpected packages: %+v", snap.Packages)
	}

	audit := AuditSnapshot(snap)
	has := func(cat, symSubstr string) bool {
		for _, f := range audit.Findings {
			if f.Category == cat && strings.Contains(f.Symbol, symSubstr) {
				return true
			}
		}
		return false
	}

	if !has("deprecated", "Legacy") {
		t.Errorf("expected deprecated finding for Legacy, got %+v", audit.Findings)
	}
	if !has("missing_context", "Fetch") {
		t.Errorf("expected missing_context finding for Fetch, got %+v", audit.Findings)
	}
	if has("missing_context", "FetchWithCtx") {
		t.Errorf("FetchWithCtx takes context.Context first and must not be flagged: %+v", audit.Findings)
	}
	if !has("returns_bool", "Delete") {
		t.Errorf("expected returns_bool finding for Delete, got %+v", audit.Findings)
	}
	if !has("exported_fields", "Service") {
		t.Errorf("expected exported_fields finding for Service, got %+v", audit.Findings)
	}
}

func TestRepoSnapshotIsDeterministic(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := CollectSnapshot(root)
	if err != nil {
		t.Fatalf("CollectSnapshot(repo): %v", err)
	}
	if len(snap.Packages) < 20 {
		t.Fatalf("expected >= 20 public packages, got %d", len(snap.Packages))
	}
	for _, p := range snap.Packages {
		if strings.Contains(p.ImportPath, "/internal") || strings.Contains(p.ImportPath, "/cmd/") || strings.Contains(p.ImportPath, "/scripts") {
			t.Errorf("non-public package leaked into snapshot: %s", p.ImportPath)
		}
	}
	diff := CompareSnapshots(snap, snap)
	if len(diff.Breaking) != 0 || len(diff.Compatible) != 0 {
		t.Fatalf("self-diff must be empty, got %+v", diff)
	}
}
