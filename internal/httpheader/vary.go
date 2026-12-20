// Package httpheader holds small HTTP header helpers shared across framework packages.
package httpheader

import (
	"net/http"
	"strings"
)

// AddVary appends name to h's Vary header unless it is already present
// (case-insensitively), preserving all existing Vary values.
func AddVary(h http.Header, name string) {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), name) {
				return
			}
		}
	}
	h.Add("Vary", name)
}
