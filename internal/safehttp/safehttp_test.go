package safehttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestIsBlockedIP(t *testing.T) {
	for _, c := range []struct {
		ip      string
		blocked bool
	}{
		{"127.0.0.1", true}, {"::1", true}, {"10.1.2.3", true}, {"172.16.0.1", true},
		{"192.168.1.1", true}, {"169.254.169.254", true}, {"100.64.0.1", true},
		{"0.0.0.0", true}, {"::ffff:127.0.0.1", true}, {"fe80::1", true}, {"fc00::1", true},
		{"64:ff9b::7f00:1", true}, {"240.0.0.1", true}, {"224.0.0.1", true},
		{"93.184.216.34", false}, {"2606:4700:4700::1111", false}, {"8.8.8.8", false},
	} {
		if got := IsBlockedIP(net.ParseIP(c.ip)); got != c.blocked {
			t.Errorf("IsBlockedIP(%s) = %v, want %v", c.ip, got, c.blocked)
		}
	}
}

// The check is at dial time, after DNS: a public-looking name that resolves
// to loopback is refused, which a check of the URL's host alone would miss.
func TestANameThatResolvesToLoopbackIsRefused(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	toLoopback := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	c := &http.Client{Transport: NewTransport(nil, false, toLoopback), CheckRedirect: NoRedirects}
	_, err := c.Get("http://hooks.example.com:" + port + "/")
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("GET = %v, want ErrBlockedAddress", err)
	}
	if hits.Load() != 0 {
		t.Fatal("the loopback server was reached through a name that resolves to it")
	}

	allowed := &http.Client{Transport: NewTransport(nil, true, nil)}
	res, err := allowed.Get(srv.URL)
	if err == nil {
		res.Body.Close()
	}
	if err != nil {
		t.Fatalf("with allowPrivate the loopback server should be reachable: %v", err)
	}
}
