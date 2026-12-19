// Package clientip finds the address of the client behind a request, for
// rate limits, throttles and blacklists: the one place that decides how far
// forwarding headers are believed.
package clientip

import (
	"net"
	"net/http"
	"strings"
)

// Peer is the address of the connection itself, from RemoteAddr. It is the
// one value a client cannot choose. An IPv6 peer comes without its brackets
// ("[::1]:443" is "::1"), and an address is returned in its canonical form.
func Peer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := canonical(host); ip != "" {
		return ip
	}
	return host
}

// Resolve returns the client's address, believing the forwarding headers
// only as far as trusted proxies wrote them.
//
// When the peer is not trusted the headers are the client's own and Peer is
// the answer. When it is, each header in headers is read in turn. A proxy
// appends the address it received the request from on the right of what
// came in ("client-claim, client, proxy1"), so a header is walked from the
// right: trusted proxies are stepped over, and the first address that is not
// one is the client. Everything left of that was written by the client and is
// never used. A value that is not an IP ends the header rather than being
// returned, so no string a client writes becomes a key. A single-value
// header such as X-Real-IP is the same walk over one entry.
//
// Order headers with the one the proxy appends to first (X-Forwarded-For):
// a header the proxy does not set itself, such as an X-Real-IP it passes on,
// is the client's.
func Resolve(r *http.Request, trusted func(ip string) bool, headers ...string) string {
	peer := Peer(r)
	if trusted == nil || !trusted(peer) {
		return peer
	}
	for _, name := range headers {
		v := r.Header.Values(name)
		if len(v) == 0 {
			continue
		}
		// Several header lines are one list, in order (RFC 9110 5.3).
		hops := strings.Split(strings.Join(v, ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			ip := canonical(strings.TrimSpace(hops[i]))
			if ip == "" {
				break
			}
			if !trusted(ip) {
				return ip
			}
		}
	}
	return peer
}

// canonical is ip in net.IP's canonical form, or "" when it is not an IP:
// "::ffff:203.0.113.7" and "203.0.113.7" are one client and one key.
func canonical(s string) string {
	ip := net.ParseIP(s)
	if ip == nil {
		return ""
	}
	return ip.String()
}
