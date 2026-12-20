package validate

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type upload struct {
	Title  string                `form:"title" validate:"required"`
	Count  *int                  `form:"count" validate:"required"`
	Tags   []string              `form:"tags"`
	Photo  *multipart.FileHeader `form:"photo" validate:"required"`
	Public bool                  `form:"public"`
}

func TestBindReadsMultipartFilesSlicesAndBools(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("title", "Hat")
	mw.WriteField("count", "0")
	mw.WriteField("tags", "a")
	mw.WriteField("tags", "b")
	mw.WriteField("public", "on")
	fw, _ := mw.CreateFormFile("photo", "hat.png")
	fw.Write([]byte("\x89PNG"))
	mw.Close()

	r := httptest.NewRequest(http.MethodPost, "/", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	got, err := Bind[upload](New(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count == nil || *got.Count != 0 || len(got.Tags) != 2 || !got.Public || got.Photo == nil || got.Photo.Filename != "hat.png" {
		t.Fatalf("bound %+v", got)
	}
}

// A field sent empty is not sent: a nil pointer, so required fails, rather
// than a pointer to 0 that would pass it.
func TestAnEmptyValueLeavesAPointerNil(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{"title": {"x"}, "count": {""}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_, err := Bind[upload](New(), r)
	errs, ok := err.(Errors)
	if !ok || errs["count"] == "" || errs["photo"] == "" {
		t.Fatalf("err = %v", err)
	}
}

// form:"-" is not a form field. Binding it under its Go name would let a
// client set what the handler meant to set itself, such as the ID that
// unique=table.column:ID uses to ignore the row being edited.
func TestAFieldTaggedDashIsNotBound(t *testing.T) {
	type in struct {
		ID   int    `form:"-" json:"-"`
		Name string `form:"name"`
	}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/", strings.NewReader("ID=5&id=5&name=x")),
		httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ID":5,"name":"x"}`)),
		httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"id":5,"name":"x"}`)),
	} {
		ct := "application/x-www-form-urlencoded"
		if r.Body != nil {
			buf := new(bytes.Buffer)
			buf.ReadFrom(r.Body)
			if strings.HasPrefix(buf.String(), "{") {
				ct = "application/json"
			}
			r.Body = io.NopCloser(buf)
		}
		r.Header.Set("Content-Type", ct)
		dst := in{ID: 1}
		if err := New().Bind(r, &dst); err != nil {
			t.Fatal(err)
		}
		if dst.ID != 1 {
			t.Fatalf("%s set the ID to %d", ct, dst.ID)
		}
	}
}

// A file field sent as plain text must not reach the string conversion, which
// panics on a type it cannot set: input must never crash the handler.
func TestAFileFieldSentAsTextIsMissingNotAPanic(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("title=x&count=1&photo=not-a-file"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_, err := Bind[upload](New(), r)
	errs, ok := err.(Errors)
	if !ok || errs["photo"] == "" {
		t.Fatalf("err = %v, want a required error on photo", err)
	}
}

// Strings are bound as sent, the way JSON binds them. Trimming here changed
// passwords at registration but not at login. required still trims to decide
// blankness.
func TestFormStringsAreNotTrimmed(t *testing.T) {
	type in struct {
		Password string `form:"password" validate:"required"`
	}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{"password": {"  secret  "}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	got, err := Bind[in](New(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.Password != "  secret  " {
		t.Fatalf("password bound as %q", got.Password)
	}
}
