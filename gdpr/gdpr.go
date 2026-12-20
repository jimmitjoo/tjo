// Package gdpr answers data-access and erasure requests (GDPR articles 15,
// 17 and 20) for a person, across every kind of personal data an
// application holds (#175).
//
// Each kind of data is a Source: it exports and erases one person's rows.
// A Registry holds the sources, and runs them together: an export is a ZIP
// with one JSON file per source and a manifest, and an erasure runs every
// source. Jobs runs both as jobs, recorded in tjo_gdpr_requests, so a
// request survives a restart and leaves a record that it was answered.
//
// The framework cannot know the columns of an application's own tables
// (the users table `tjo make auth` writes belongs to the application), so
// those are registered with Table. docs/gdpr.md has the setup.
package gdpr

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/jimmitjoo/tjo/tenant"
)

const crossTenantGDPRReason = "gdpr: a data subject's request covers every tenant"

// subjectContext attaches tenant.All when ctx carries neither a single tenant
// nor All, so a data subject's export or erasure covers every tenant on
// TenantOwned logs and tenanted tables (#603). An explicit single-tenant or
// All scope already on ctx is preserved.
func subjectContext(ctx context.Context) context.Context {
	id, all, _ := tenant.Scope(ctx)
	if id != "" || all {
		return ctx
	}
	return tenant.All(ctx, crossTenantGDPRReason)
}

// Subject is the person a request is about. ID is the user's ID as the
// application stores it, as text: a source whose key is a number binds it
// as one. Email reaches rows that are keyed by address, such as
// invitations; it may be empty.
type Subject struct {
	ID    string
	Email string
}

// Source is one kind of personal data.
//
// Export returns the subject's data, as anything encoding/json marshals.
// Erase removes it, or makes it anonymous where other records must stay; it
// must be idempotent, because a job that failed halfway runs it again.
type Source interface {
	Name() string
	Export(ctx context.Context, s Subject) (any, error)
	Erase(ctx context.Context, s Subject) error
}

// validName is a source's name, which is a file name in the export.
var validName = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// Registry is the sources of an application. Register them at start; a
// Registry is safe for concurrent Export and Erase once it is in use.
type Registry struct {
	sources []Source
	now     func() time.Time
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{now: time.Now}
}

// SetClock sets the clock the manifest's generated_at is read from. Nil is
// time.Now.
func (r *Registry) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	r.now = now
}

// Register adds sources. A name is 1 to 64 characters of a-z, 0-9, _ and -,
// is not "manifest", and is not taken; anything else is refused, and so is
// a nil source.
//
// Erase runs the sources in the reverse order of registration: register
// the one the others hang off (the users table) first, so that a failure
// halfway leaves the person there to retry from.
func (r *Registry) Register(sources ...Source) error {
	for _, src := range sources {
		if src == nil {
			return errors.New("gdpr: Register needs a source")
		}
		name := src.Name()
		if !validName.MatchString(name) || name == "manifest" {
			return fmt.Errorf("gdpr: %q is not a source name: 1 to 64 of a-z, 0-9, _ and -, and not manifest", name)
		}
		for _, have := range r.sources {
			if have.Name() == name {
				return fmt.Errorf("gdpr: the source %q is registered twice", name)
			}
		}
		r.sources = append(r.sources, src)
	}
	return nil
}

type manifest struct {
	SubjectID   string    `json:"subject_id"`
	GeneratedAt time.Time `json:"generated_at"`
	Files       []string  `json:"files"`
}

// Export writes the subject's data to w as a ZIP: <source>.json for each
// source, in the order of registration, and manifest.json, which names the
// subject, when the export was made and its files.
//
// Every source is read before anything is written, and a source that fails
// fails the export with nothing written: an answer to a data-access request
// that leaves a source out without saying so is a wrong answer.
func (r *Registry) Export(ctx context.Context, s Subject, w io.Writer) error {
	if s.ID == "" {
		return errors.New("gdpr: Export needs a subject ID")
	}
	ctx = subjectContext(ctx)
	files := make([][]byte, len(r.sources))
	m := manifest{SubjectID: s.ID, GeneratedAt: r.now().UTC(), Files: make([]string, len(r.sources))}
	for i, src := range r.sources {
		data, err := src.Export(ctx, s)
		if err != nil {
			return fmt.Errorf("gdpr: export %s: %w", src.Name(), err)
		}
		if files[i], err = json.MarshalIndent(data, "", "  "); err != nil {
			return fmt.Errorf("gdpr: export %s: %w", src.Name(), err)
		}
		m.Files[i] = src.Name() + ".json"
	}
	index, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	for i, name := range m.Files {
		if err := writeFile(zw, name, files[i], m.GeneratedAt); err != nil {
			return err
		}
	}
	if err := writeFile(zw, "manifest.json", index, m.GeneratedAt); err != nil {
		return err
	}
	return zw.Close()
}

func writeFile(zw *zip.Writer, name string, data []byte, at time.Time) error {
	f, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: at})
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}

// Erase erases the subject from every source, in the reverse order of
// registration. A source that fails does not stop the others; the error
// names every source that failed, and running Erase again retries them.
func (r *Registry) Erase(ctx context.Context, s Subject) error {
	if s.ID == "" {
		return errors.New("gdpr: Erase needs a subject ID")
	}
	ctx = subjectContext(ctx)
	var errs []error
	for i := len(r.sources) - 1; i >= 0; i-- {
		if err := r.sources[i].Erase(ctx, s); err != nil {
			errs = append(errs, fmt.Errorf("gdpr: erase %s: %w", r.sources[i].Name(), err))
		}
	}
	return errors.Join(errs...)
}
