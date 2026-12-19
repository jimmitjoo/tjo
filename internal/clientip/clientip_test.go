package clientip

import (
	"net/http/httptest"
	"testing"
)

func TestResolve(t *testing.T) {
	trusted := func(set ...string) func(string) bool {
		return func(ip string) bool {
			for _, s := range set {
				if ip == s {
					return true
				}
			}
			return false
		}
	}
	for _, c := range []struct {
		name    string
		remote  string
		xff     []string // header lines
		realIP  string
		trusted func(string) bool
		want    string
	}{
		{"untrusted peer ignores headers", "198.51.100.9:1", []string{"203.0.113.1"}, "203.0.113.2", trusted("127.0.0.1"), "198.51.100.9"},
		{"nil trust ignores headers", "127.0.0.1:1", []string{"203.0.113.1"}, "", nil, "127.0.0.1"},
		{"rightmost untrusted hop", "127.0.0.1:1", []string{"203.0.113.1, 198.51.100.7"}, "", trusted("127.0.0.1"), "198.51.100.7"},
		{"steps over a chain of proxies", "127.0.0.1:1", []string{"198.51.100.7, 10.0.0.2"}, "", trusted("127.0.0.1", "10.0.0.2"), "198.51.100.7"},
		{"several header lines are one list", "127.0.0.1:1", []string{"203.0.113.1", "198.51.100.7"}, "", trusted("127.0.0.1"), "198.51.100.7"},
		{"a hop that is no IP ends the walk", "127.0.0.1:1", []string{"203.0.113.1, garbage"}, "", trusted("127.0.0.1"), "127.0.0.1"},
		{"then X-Real-IP is read", "127.0.0.1:1", []string{"garbage"}, "203.0.113.5", trusted("127.0.0.1"), "203.0.113.5"},
		{"an X-Real-IP that is no IP is not a key", "127.0.0.1:1", nil, "not-an-ip", trusted("127.0.0.1"), "127.0.0.1"},
		{"all hops trusted falls back to the peer", "127.0.0.1:1", []string{"10.0.0.2"}, "", trusted("127.0.0.1", "10.0.0.2"), "127.0.0.1"},
		{"IPv6 peer without brackets", "[::1]:443", []string{"2001:db8::7"}, "", trusted("::1"), "2001:db8::7"},
		{"mapped IPv4 is one key", "127.0.0.1:1", []string{"::ffff:198.51.100.7"}, "", trusted("127.0.0.1"), "198.51.100.7"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = c.remote
			for _, v := range c.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			if c.realIP != "" {
				r.Header.Set("X-Real-IP", c.realIP)
			}
			if got := Resolve(r, c.trusted, "X-Forwarded-For", "X-Real-IP"); got != c.want {
				t.Fatalf("Resolve = %q, want %q", got, c.want)
			}
		})
	}
}

func TestPeerKeepsWhatIsNoAddress(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "pipe"
	if got := Peer(r); got != "pipe" {
		t.Fatalf("Peer = %q, want the RemoteAddr as it is", got)
	}
}
