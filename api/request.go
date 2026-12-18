package api

import (
	"net/http"

	"github.com/jimmitjoo/tjo/internal/jsonstrict"
)

// DefaultMaxBodyBytes caps request bodies read by ReadJSON (1 MiB).
const DefaultMaxBodyBytes = 1 << 20

// ErrDuplicateJSONKey is returned when a request body names the same object
// member twice. See internal/jsonstrict for why encoding/json does not.
var ErrDuplicateJSONKey = jsonstrict.ErrDuplicateKey

// ReadJSON decodes a single JSON value from r.Body into dst.
//
// It enforces DefaultMaxBodyBytes via http.MaxBytesReader, rejects duplicate
// object keys (which encoding/json silently resolves last-write-wins), and
// rejects trailing JSON values after the first object.
func ReadJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, DefaultMaxBodyBytes)
	return jsonstrict.DecodeRequest(r, dst, DefaultMaxBodyBytes)
}
