// Package safehttp builds HTTP transports for requests to URLs the
// application does not control, such as webhook endpoints a customer
// configures: they refuse to dial loopback, private, link-local and other
// non-public addresses, and never go through a proxy from the environment.
//
// webhook.Outbound and the notify webhook channel both use it, so the two
// guards cannot drift apart.
package safehttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// ErrBlockedAddress is a dial refused because the host resolved to an
// address that is not public.
var ErrBlockedAddress = errors.New("safehttp: address is not public")

// Lookup resolves a host, with the signature of net.Resolver.LookupIPAddr.
type Lookup func(ctx context.Context, host string) ([]net.IPAddr, error)

// NoRedirects is an http.Client CheckRedirect that hands back the redirect
// itself. A redirect from a public URL can name an internal one, and the
// client would re-send the request, body included, there.
func NoRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewTransport returns a copy of base (http.DefaultTransport when nil) whose
// dialer checks every address a host resolves to and refuses the connection
// if any is not public. The check is at dial time, after DNS, so a public
// name that resolves to 127.0.0.1 is refused too. With allowPrivate the
// dialer is a plain one (for development and tests).
func NewTransport(base *http.Transport, allowPrivate bool, lookup Lookup) *http.Transport {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else {
		tr = http.DefaultTransport.(*http.Transport).Clone()
	}
	if allowPrivate {
		tr.DialContext = dialer.DialContext
		return tr
	}
	// Never inherit ProxyFromEnvironment: an HTTP(S)_PROXY bypasses the dialer
	// IP check because the proxy resolves the target host itself.
	tr.Proxy = nil
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if IsBlockedIP(ip.IP) {
				return nil, fmt.Errorf("%w: %s resolved to %s", ErrBlockedAddress, host, ip.IP)
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			return nil, fmt.Errorf("%w: no addresses for %s", ErrBlockedAddress, host)
		}
		return nil, lastErr
	}
	return tr
}

var (
	thisNetPrefix        = netip.MustParsePrefix("0.0.0.0/8")
	cgnatPrefix          = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix      = netip.MustParsePrefix("198.18.0.0/15")
	reservedV4Prefix     = netip.MustParsePrefix("240.0.0.0/4")
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")
	nat64LocalPrefix     = netip.MustParsePrefix("64:ff9b:1::/48")
)

// IsBlockedIP reports whether ip is not a public unicast address: loopback,
// private, link-local, multicast, unspecified, and the special-purpose
// ranges (this network, CGNAT, benchmarking, reserved, NAT64). An address
// that cannot be parsed is blocked.
func IsBlockedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		thisNetPrefix.Contains(addr) ||
		cgnatPrefix.Contains(addr) ||
		benchmarkPrefix.Contains(addr) ||
		reservedV4Prefix.Contains(addr) ||
		nat64WellKnownPrefix.Contains(addr) ||
		nat64LocalPrefix.Contains(addr)
}
