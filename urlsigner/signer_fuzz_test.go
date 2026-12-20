package urlsigner

import (
	"testing"
	"time"
)

// A signed URL verifies with its own secret and only with it, any change to
// one of its bytes breaks it, and a token the fuzzer makes up never verifies
// (#181).
func FuzzSigner(f *testing.F) {
	f.Add("https://example.com/download?file=a.pdf", "s3cret", 3, byte('x'), "x.y")
	f.Add("", "k", 0, byte(0), "")
	f.Add("/a?hash=b&hash=c.d", "k", 100, byte('.'), "?hash=AAAAAAAAAAA.AAAA")
	f.Fuzz(func(t *testing.T, data, secret string, at int, b byte, made string) {
		s := &Signer{Secret: []byte(secret)}
		if s.VerifyToken(made) && secret != "" {
			// Only possible by guessing an HMAC-SHA256.
			t.Fatalf("a made-up token verified: %q", made)
		}
		_ = s.Verify(made, time.Hour) // never panics

		if secret == "" {
			if s.VerifyToken(s.GenerateTokenFromString(data)) {
				t.Fatal("a signer without a secret verified a token")
			}
			return
		}
		token := s.GenerateTokenFromString(data)
		if err := s.Verify(token, time.Hour); err != nil {
			t.Fatalf("its own token did not verify: %v (%q)", err, token)
		}
		if (&Signer{Secret: []byte(secret + "x")}).VerifyToken(token) {
			t.Fatal("another secret verified the token")
		}
		if err := s.Verify(token, 0); err != ErrExpiredToken {
			t.Fatalf("maxAge 0: %v", err)
		}
		if at < 0 {
			at = -at
		}
		if at < 0 { // the most negative int
			at = 0
		}
		i := at % len(token)
		if token[i] == b {
			return
		}
		tampered := token[:i] + string(b) + token[i+1:]
		if s.VerifyToken(tampered) {
			t.Fatalf("changing byte %d of %q to %q still verified", i, token, b)
		}
	})
}
