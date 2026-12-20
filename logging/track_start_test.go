package logging

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TrackStart reports whether the response has begun, through the same
// writer RecoveryMiddleware uses, for a recoverer of another package (#305).
func TestTrackStartReportsABegunResponse(t *testing.T) {
	for name, act := range map[string]func(http.ResponseWriter){
		"nothing":  func(http.ResponseWriter) {},
		"a header": func(w http.ResponseWriter) { w.Header().Set("X", "1") },
		"a 103":    func(w http.ResponseWriter) { w.WriteHeader(http.StatusEarlyHints) },
		"a status": func(w http.ResponseWriter) { w.WriteHeader(http.StatusAccepted) },
		"a byte":   func(w http.ResponseWriter) { w.Write([]byte("x")) },
		"a flush":  func(w http.ResponseWriter) { http.NewResponseController(w).Flush() },
	} {
		w, started := TrackStart(httptest.NewRecorder())
		act(w)
		want := name == "a status" || name == "a byte" || name == "a flush"
		if started() != want {
			t.Errorf("%s: started = %v, want %v", name, started(), want)
		}
	}
}
