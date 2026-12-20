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
					{Kind: "type", Name: "Provider", Signature: "interface{Send(string) error}"},
					{Kind: "interface_method", Name: "Provider.Send", Signature: "func(string) error"},
					{Kind: "method", Name: "(*Cfg).Reload", Signature: "func() error"},
					{Kind: "type", Name: "Box", TypeParams: "[T0 any]", Signature: "struct{V T0}"},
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
					{Kind: "type", Name: "Provider", Sealed: true, Signature: "interface{Send(string) error; sealed()}"},
					{Kind: "interface_method", Name: "Provider.Send", Signature: "func(string) error"},
					{Kind: "method", Name: "Cfg.Reload", Signature: "func() error"},
					{Kind: "type", Name: "Box", TypeParams: "[T0 comparable]", Signature: "struct{V T0}"},
				},
			},
		},
	}

	diff := CompareSnapshots(base, curr)

	wantBreaking := []string{"Removed", "Changed", "Cfg.Port", "Store.Put", "Provider", "Box"}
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

	wantCompat := []string{"Added", "Cfg.TLS", "Cfg.Reload"}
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

func collectSynthetic(t *testing.T, src string) APISnapshot {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/diffcase\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := CollectSnapshot(dir)
	if err != nil {
		t.Fatalf("CollectSnapshot: %v", err)
	}
	return snap
}

// Fail-first regressions from #582 review (#178):
// 1. Renaming function/method/callback parameters is compatible, not breaking.
// 2. Adding an unexported method to an exported interface is breaking.
// 3. Widening (*T).M to T.M is compatible; narrowing T.M to (*T).M is breaking.
// 4. Changing an exported constant's value is breaking.
// 5. Changing a generic type parameter constraint is breaking, renaming T -> V is not.
func TestDiffHardeningEndToEnd(t *testing.T) {
	t.Run("parameter_rename_is_compatible", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
import "context"
func With(ctx context.Context, n int) (res string, err error) { return "", nil }
func On(cb func(a int) (ok bool)) {}
type S struct{}
func (*S) Do(input string, opts ...string) error { return nil }
`)
		curr := collectSynthetic(t, `package diffcase
import "context"
func With(parent context.Context, count int) (out string, failure error) { return "", nil }
func On(handler func(x int) (done bool)) {}
type S struct{}
func (*S) Do(raw string, flags ...string) error { return nil }
`)
		diff := CompareSnapshots(base, curr)
		if len(diff.Breaking) != 0 {
			t.Fatalf("parameter rename reported as breaking: %+v", diff.Breaking)
		}
	})

	t.Run("unexported_method_on_exported_interface_is_breaking", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
type Provider interface {
	Send(msg string) error
}
`)
		curr := collectSynthetic(t, `package diffcase
type Provider interface {
	Send(msg string) error
	sealed()
}
`)
		diff := CompareSnapshots(base, curr)
		if len(diff.Breaking) != 1 || diff.Breaking[0].Symbol != "Provider" {
			t.Fatalf("sealing exported interface: Breaking = %+v, want 1 breaking item for Provider", diff.Breaking)
		}
	})

	t.Run("receiver_widening_compatible_and_narrowing_breaking", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
type Widget struct{}
func (*Widget) Widen() string { return "" }
func (Widget) Narrow() string { return "" }
`)
		curr := collectSynthetic(t, `package diffcase
type Widget struct{}
func (Widget) Widen() string { return "" }
func (*Widget) Narrow() string { return "" }
`)
		diff := CompareSnapshots(base, curr)
		if len(diff.Breaking) != 1 || diff.Breaking[0].Symbol != "Widget.Narrow" {
			t.Fatalf("Breaking = %+v, want only Widget.Narrow", diff.Breaking)
		}
	})

	t.Run("const_value_change_is_breaking", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
const Max = 10
const Name = "v1"
`)
		curr := collectSynthetic(t, `package diffcase
const Max = 20
const Name = "v1"
`)
		diff := CompareSnapshots(base, curr)
		if len(diff.Breaking) != 1 || diff.Breaking[0].Symbol != "Max" {
			t.Fatalf("Breaking = %+v, want only Max", diff.Breaking)
		}
	})

	t.Run("generic_constraint_change_breaking_rename_compatible", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
type Box[T any] struct { Value T }
func (b *Box[T]) Get() T { return b.Value }
`)
		renamed := collectSynthetic(t, `package diffcase
type Box[V any] struct { Value V }
func (b *Box[V]) Get() V { return b.Value }
`)
		if diff := CompareSnapshots(base, renamed); len(diff.Breaking) != 0 {
			t.Fatalf("renaming type param T->V reported as breaking: %+v", diff.Breaking)
		}
		tightened := collectSynthetic(t, `package diffcase
type Box[T comparable] struct { Value T }
func (b *Box[T]) Get() T { return b.Value }
`)
		diff := CompareSnapshots(base, tightened)
		if len(diff.Breaking) == 0 {
			t.Fatalf("tightening constraint any->comparable was not reported as breaking")
		}
		foundBox := false
		for _, b := range diff.Breaking {
			if b.Symbol == "Box" {
				foundBox = true
			}
		}
		if !foundBox {
			t.Fatalf("expected breaking item for Box, got %+v", diff.Breaking)
		}
	})

	t.Run("type_alias_unaliased_is_compatible", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
func Echo(v interface{}, id string) interface{} { return v }
`)
		curr := collectSynthetic(t, `package diffcase
type ID = string
func Echo(v any, id ID) any { return v }
`)
		if diff := CompareSnapshots(base, curr); len(diff.Breaking) != 0 {
			t.Fatalf("alias equivalence reported as breaking: %+v", diff.Breaking)
		}
	})

	t.Run("added_method_on_already_sealed_interface_is_compatible", func(t *testing.T) {
		base := collectSynthetic(t, `package diffcase
type Sealed interface {
	Send() error
	sealed()
}
`)
		curr := collectSynthetic(t, `package diffcase
type Sealed interface {
	Send() error
	Close() error
	sealed()
}
`)
		if diff := CompareSnapshots(base, curr); len(diff.Breaking) != 0 {
			t.Fatalf("method added to already-sealed interface reported as breaking: %+v", diff.Breaking)
		}
	})
}
