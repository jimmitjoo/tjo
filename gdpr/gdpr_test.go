package gdpr_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/gdpr"
)

// fake is a source that keeps rows per subject in memory.
type fake struct {
	name     string
	rows     map[string][]string
	failWith error
	erased   *[]string // the order sources were erased in, shared
}

func (f *fake) Name() string { return f.name }

func (f *fake) Export(_ context.Context, s gdpr.Subject) (any, error) {
	if f.failWith != nil {
		return nil, f.failWith
	}
	return f.rows[s.ID], nil
}

func (f *fake) Erase(_ context.Context, s gdpr.Subject) error {
	if f.erased != nil {
		*f.erased = append(*f.erased, f.name)
	}
	if f.failWith != nil {
		return f.failWith
	}
	delete(f.rows, s.ID)
	return nil
}

func readZip(t *testing.T, b []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = data
	}
	return out
}

// A source's name becomes a file in the export, so it is a plain name:
// not the manifest's, not a path, and not taken twice.
func TestRegisterRefusesNamesThatAreNotPlainFileNames(t *testing.T) {
	for _, name := range []string{"", "manifest", "../etc", "a/b", `a\b`, "Notes", "a.json", strings.Repeat("a", 65)} {
		if err := gdpr.NewRegistry().Register(&fake{name: name}); err == nil {
			t.Errorf("Register accepted the name %q", name)
		}
	}
	r := gdpr.NewRegistry()
	if err := r.Register(&fake{name: "notes"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(&fake{name: "notes"}); err == nil {
		t.Error("Register accepted a name twice")
	}
	if err := r.Register(nil); err == nil {
		t.Error("Register accepted a nil source")
	}
}

// The export is a ZIP with one JSON file per source and a manifest, and
// holds only the subject's own data.
func TestExportIsOneFilePerSourceAndAManifest(t *testing.T) {
	r := gdpr.NewRegistry()
	r.SetClock(func() time.Time { return time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC) })
	if err := r.Register(
		&fake{name: "notes", rows: map[string][]string{"1": {"a's note"}, "2": {"b's note"}}},
		&fake{name: "orders", rows: map[string][]string{"1": {"#100"}}},
	); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := r.Export(context.Background(), gdpr.Subject{ID: "1"}, &buf); err != nil {
		t.Fatal(err)
	}
	files := readZip(t, buf.Bytes())
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "manifest.json,notes.json,orders.json" {
		t.Fatalf("files %v", names)
	}
	var notes []string
	if err := json.Unmarshal(files["notes.json"], &notes); err != nil || len(notes) != 1 || notes[0] != "a's note" {
		t.Errorf("notes.json = %s (%v)", files["notes.json"], err)
	}
	var manifest struct {
		SubjectID   string    `json:"subject_id"`
		GeneratedAt time.Time `json:"generated_at"`
		Files       []string  `json:"files"`
	}
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SubjectID != "1" || !manifest.GeneratedAt.Equal(time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)) ||
		strings.Join(manifest.Files, ",") != "notes.json,orders.json" {
		t.Errorf("manifest = %+v", manifest)
	}
}

// A source that fails fails the whole export, and nothing is written: an
// answer to a data-access request that leaves a source out without saying
// so is a wrong answer.
func TestAnExportWithAFailingSourceWritesNothing(t *testing.T) {
	boom := errors.New("boom")
	r := gdpr.NewRegistry()
	if err := r.Register(&fake{name: "notes", rows: map[string][]string{"1": {"x"}}}, &fake{name: "orders", failWith: boom}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	err := r.Export(context.Background(), gdpr.Subject{ID: "1"}, &buf)
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "orders") {
		t.Errorf("Export = %v, want boom naming the source", err)
	}
	if buf.Len() != 0 {
		t.Errorf("a failed export wrote %d bytes", buf.Len())
	}
}

// Erase runs every source, in the reverse order of registration, also after
// one fails, and returns every error.
func TestEraseRunsEverySourceInReverseAndJoinsTheErrors(t *testing.T) {
	var order []string
	boom := errors.New("boom")
	notes := &fake{name: "notes", rows: map[string][]string{"1": {"x"}, "2": {"y"}}, erased: &order}
	r := gdpr.NewRegistry()
	if err := r.Register(
		&fake{name: "users", rows: map[string][]string{}, erased: &order},
		notes,
		&fake{name: "broken", failWith: boom, erased: &order},
	); err != nil {
		t.Fatal(err)
	}
	err := r.Erase(context.Background(), gdpr.Subject{ID: "1"})
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "broken") {
		t.Errorf("Erase = %v, want boom naming the source", err)
	}
	if strings.Join(order, ",") != "broken,notes,users" {
		t.Errorf("erased in the order %v", order)
	}
	if _, ok := notes.rows["1"]; ok || len(notes.rows["2"]) != 1 {
		t.Errorf("notes after erasing subject 1: %v", notes.rows)
	}
}

// A request is about someone: an empty ID is refused, not run against
// every row whose key is empty.
func TestASubjectNeedsAnID(t *testing.T) {
	r := gdpr.NewRegistry()
	if err := r.Register(&fake{name: "notes"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Export(context.Background(), gdpr.Subject{}, io.Discard); err == nil {
		t.Error("Export ran without a subject ID")
	}
	if err := r.Erase(context.Background(), gdpr.Subject{Email: "a@example.com"}); err == nil {
		t.Error("Erase ran without a subject ID")
	}
}
