package clientip

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Whatever a client puts in the forwarding headers, Resolve answers with the
// peer or with one canonical address from them, and only reads them when the
// peer is trusted (#181).
func FuzzResolve(f *testing.F) {
	f.Add("10.0.0.1:1234", "203.0.113.7, 10.0.0.2", "198.51.100.1", true)
	f.Add("[::1]:80", "", "::ffff:1.2.3.4", false)
	f.Add("garbage", ",,, ,", "1.2.3.4\x00", true)
	f.Add("10.0.0.1:1", "1.1.1.1,unknown,10.0.0.9", "", true)
	f.Fuzz(func(t *testing.T, remote, xff, real string, trustPeer bool) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", xff)
		r.Header.Add("X-Forwarded-For", real)
		r.Header.Set("X-Real-IP", real)
		peer := Peer(r)
		trusted := func(ip string) bool {
			if ip == peer {
				return trustPeer
			}
			p := net.ParseIP(ip)
			return p != nil && p.IsPrivate()
		}

		got := Resolve(r, trusted, "X-Forwarded-For", "X-Real-IP")
		if want := model(r, peer, trusted); got != want {
			t.Fatalf("Resolve = %q, want %q (peer %q, xff %q, real %q)", got, want, peer, xff, real)
		}
		if got == peer {
			return
		}
		if !trustPeer {
			t.Fatalf("an untrusted peer %q got %q from its own headers", peer, got)
		}
		if ip := net.ParseIP(got); ip == nil || ip.String() != got || trusted(got) {
			t.Fatalf("Resolve = %q, not a canonical untrusted address", got)
		}
	})
}

// model is what Resolve means, written out plainly: from a trusted peer,
// walk each header's hops from the right, stop that header at the first one
// that is not an address, and take the first untrusted address.
func model(r *http.Request, peer string, trusted func(string) bool) string {
	if !trusted(peer) {
		return peer
	}
	for _, name := range []string{"X-Forwarded-For", "X-Real-IP"} {
		var hops []string
		for _, line := range r.Header.Values(name) {
			hops = append(hops, strings.Split(line, ",")...)
		}
		for i := len(hops) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(hops[i]))
			if ip == nil {
				break
			}
			if !trusted(ip.String()) {
				return ip.String()
			}
		}
	}
	return peer
}
