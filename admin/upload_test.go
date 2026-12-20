package admin

import (
	"bytes"
	"context"
	"database/sql"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/filesystems"
)

// A multipart filename is whatever the client felt like sending, and a store
// that joins it onto a folder writes where it was told to.
func TestSafeFilename(t *testing.T) {
	tests := map[string]string{
		"portrait.png":              "portrait.png",
		"../../etc/cron.d/backdoor": "backdoor",
		"/etc/passwd":               "passwd",
		`..\..\windows\system32\a`:  "a",
		"a b c.txt":                 "a-b-c.txt",
		"..":                        "",
		"/":                         "",
		"":                          "",
		"héllo.png":                 "h-llo.png",
	}

	for input, want := range tests {
		if got := safeFilename(input); got != want {
			t.Errorf("safeFilename(%q) = %q, want %q", input, got, want)
		}
	}
}

// A name cut to its last 128 bytes follows the same rules as a short one: it
// neither starts nor ends with '.' or '-', wherever the cut falls.
func TestSafeFilenameShortenedNameKeepsTheRules(t *testing.T) {
	for _, cut := range []string{".", "-", "..", "-.", ".-"} {
		// The last 128 bytes are cut, then the b's, then ".png".
		input := strings.Repeat("a", 40) + cut + strings.Repeat("b", 124-len(cut)) + ".png"
		got := safeFilename(input)
		if len(got) > 128 {
			t.Errorf("safeFilename(%q) is %d bytes, want at most 128", input, len(got))
		}
		if strings.Trim(got, "-.") != got {
			t.Errorf("safeFilename(%q) = %q, which starts or ends with '.' or '-'", input, got)
		}
		if !strings.HasSuffix(got, ".png") {
			t.Errorf("safeFilename(%q) = %q, lost its extension", input, got)
		}
	}
	if got, want := safeFilename("photo"+strings.Repeat("-", 200)), "photo"; got != want {
		t.Errorf("a name with a long run of '-' after it: got %q, want %q", got, want)
	}
}

// uploads through a file field reach the uploader, and what it returns is what
// lands in the column.
func TestFileFieldWritesWhatTheUploaderReturns(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		var (
			gotField string
			gotName  string
		)

		panel := New(Config{
			DB: db, Driver: driver, Authorizer: AllowAll,
			Uploads: UploaderFunc(func(ctx Context, field string, file multipart.File, header *multipart.FileHeader) (string, error) {
				gotField = field
				gotName = header.Filename
				return "uploads/stored-key.png", nil
			}),
		})
		panel.Register(Resource{
			Model: Article{}, Table: "articles",
			FieldOverrides: map[string]Field{
				"body": {Label: "Cover", Kind: KindFile},
			},
		})
		h := panel.Handler("/admin")

		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		form.WriteField("title", "With a cover")
		part, err := form.CreateFormFile("body", "cover.png")
		if err != nil {
			t.Fatal(err)
		}
		part.Write([]byte("not really a png"))
		form.Close()

		r := httptest.NewRequest("POST", "/r/articles/1", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)

		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%d\n%s", rec.Code, rec.Body.String())
		}
		if gotField != "body" || gotName != "cover.png" {
			t.Fatalf("the uploader got field=%q name=%q", gotField, gotName)
		}

		var stored string
		if err := db.QueryRow(`SELECT body FROM articles WHERE id = 1`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != "uploads/stored-key.png" {
			t.Fatalf("the column holds %q, want what the uploader returned", stored)
		}
	})
}

// Submitting the form without choosing a new file must not blank the column.
func TestAnEmptyFileFieldLeavesTheValueAlone(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, driver string) {
		seed(t, db, driver)

		panel := New(Config{
			DB: db, Driver: driver, Authorizer: AllowAll,
			Uploads: UploaderFunc(func(Context, string, multipart.File, *multipart.FileHeader) (string, error) {
				t.Fatal("the uploader was called for an empty file field")
				return "", nil
			}),
		})
		panel.Register(Resource{
			Model: Article{}, Table: "articles",
			FieldOverrides: map[string]Field{"body": {Label: "Cover", Kind: KindFile}},
		})
		h := panel.Handler("/admin")

		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		form.WriteField("title", "Unchanged cover")
		form.Close()

		r := httptest.NewRequest("POST", "/r/articles/1", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)

		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%d\n%s", rec.Code, rec.Body.String())
		}

		var stored string
		if err := db.QueryRow(`SELECT body FROM articles WHERE id = 1`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stored, "body of First post") {
			t.Fatalf("the column was overwritten with %q", stored)
		}
	})
}

func TestFileStoreRejectsWhatItWasNotAskedToAccept(t *testing.T) {
	store := FileStore{FS: nil, AllowedExtensions: []string{".png"}}

	if _, err := store.Upload(Context{}, "cover", nil, &multipart.FileHeader{Filename: "x.png"}); err == nil {
		t.Error("uploading with no filesystem configured did not fail")
	}
}

type recordingFS struct {
	gotCtx    context.Context
	gotFolder string
}

func (f *recordingFS) Put(ctx context.Context, fileName, folder string) error {
	f.gotCtx = ctx
	f.gotFolder = folder
	return nil
}

func (f *recordingFS) Get(context.Context, string, ...string) error { return nil }
func (f *recordingFS) List(context.Context, string) ([]filesystems.Listing, error) {
	return nil, nil
}
func (f *recordingFS) Delete(context.Context, []string) error { return nil }

type nopCloserReader struct{ *bytes.Reader }

func (nopCloserReader) Close() error { return nil }

func TestFileStorePropagatesContextToFS(t *testing.T) {
	type ctxKey struct{}
	reqCtx := context.WithValue(context.Background(), ctxKey{}, "req-1")
	fs := &recordingFS{}
	store := FileStore{FS: fs, Folder: "covers", AllowedExtensions: []string{".png"}}

	payload := []byte("png-bytes")
	stored, err := store.Upload(
		Context{Context: reqCtx},
		"cover",
		nopCloserReader{bytes.NewReader(payload)},
		&multipart.FileHeader{Filename: "cover.png", Size: int64(len(payload))},
	)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if stored != "covers/cover.png" {
		t.Errorf("stored path = %q, want covers/cover.png", stored)
	}
	if fs.gotCtx != reqCtx {
		t.Error("FileStore.Upload did not forward request context to filesystems.FS.Put")
	}
	if fs.gotFolder != "covers" {
		t.Errorf("folder = %q, want covers", fs.gotFolder)
	}
}
