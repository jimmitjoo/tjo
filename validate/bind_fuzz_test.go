package validate

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fuzzForm struct {
	Name   string                  `form:"name"`
	Age    int                     `form:"age"`
	Small  int8                    `form:"small"`
	Count  *uint16                 `form:"count"`
	Price  float64                 `form:"price"`
	OK     bool                    `form:"ok"`
	Tags   []string                `form:"tags"`
	IDs    []int64                 `form:"ids"`
	Born   time.Time               `form:"born"`
	Photo  *multipart.FileHeader   `form:"photo"`
	Files  []*multipart.FileHeader `form:"files"`
	Secret string                  `form:"-"`
}

// Any form values decode without a panic, an integer field is set only from
// a value strconv takes, and a form:"-" field is never set (#181).
func FuzzDecodeValues(f *testing.F) {
	f.Add("ada", "42", "-128", "65535", "1.5", "yes", "x", "1", "2026-06-01", "s")
	f.Add("", "", "", "", "", "", "", "", "", "")
	f.Add("\x00", "99999999999999999999", "128", "-1", "NaN", "maybe", "", "a", "2026-13-01", "s")
	f.Fuzz(func(t *testing.T, name, age, small, count, price, ok, tag, id, born, secret string) {
		var dst fuzzForm
		errs := DecodeValues(context.Background(), &dst, "form", map[string][]string{
			"name": {name}, "age": {age}, "small": {small}, "count": {count}, "price": {price},
			"ok": {ok}, "tags": {tag, tag}, "ids": {id, id}, "born": {born}, "photo": {"x"}, "files": {"y"}, "-": {secret}, "Secret": {secret},
		})
		if dst.Secret != "" {
			t.Fatal("a form:\"-\" field was set")
		}
		if dst.Photo != nil || dst.Files != nil {
			t.Fatal("a text value set a file field")
		}
		if dst.Name != name {
			t.Fatalf("name %q, sent %q", dst.Name, name)
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(age), 10, 0); err == nil {
			if dst.Age != int(n) || errs["age"] != "" {
				t.Fatalf("age %d (%v), sent %q", dst.Age, errs["age"], age)
			}
		} else if dst.Age != 0 || (strings.TrimSpace(age) != "" && errs["age"] == "") {
			t.Fatalf("age %d (%v) from %q", dst.Age, errs["age"], age)
		}
		if _, err := strconv.ParseInt(strings.TrimSpace(small), 10, 8); err != nil && dst.Small != 0 {
			t.Fatalf("small %d from %q", dst.Small, small)
		}
		if dst.Count != nil && strings.TrimSpace(count) == "" {
			t.Fatal("an empty count is not nil")
		}
	})
}

// A multipart or urlencoded body of any shape decodes, or fails with
// ErrBadRequest, without a panic.
func FuzzDecodeBody(f *testing.F) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	_ = w.SetBoundary("XyZ")
	_ = w.WriteField("name", "ada")
	fw, _ := w.CreateFormFile("photo", "a.png")
	_, _ = fw.Write([]byte("\x89PNG"))
	_ = w.Close()
	f.Add(b.Bytes(), "multipart/form-data; boundary=XyZ")
	f.Add([]byte("name=ada&age=1&tags=a&tags=b"), "application/x-www-form-urlencoded")
	f.Add([]byte("--XyZ\r\nContent-Disposition: form-data; name=\"photo\"; filename=\"../../x\"\r\n\r\n"), "multipart/form-data; boundary=XyZ")
	f.Add([]byte("%zz=%"), "application/x-www-form-urlencoded")
	f.Fuzz(func(t *testing.T, body []byte, contentType string) {
		if strings.Contains(strings.ToLower(contentType), "json") {
			return // JSON has its own decoder
		}
		r := httptest.NewRequest("POST", "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		var dst fuzzForm
		_ = Decode(r, &dst)
		if dst.Secret != "" {
			t.Fatal("a form:\"-\" field was set")
		}
	})
}
