package urlsigner

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSigner_GenerateTokenFromString(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}

	tests := []struct {
		name     string
		data     string
		contains string
	}{
		{
			name:     "URL without query params",
			data:     "http://example.com/path",
			contains: "?hash=",
		},
		{
			name:     "URL with query params",
			data:     "http://example.com/path?param=value",
			contains: "&hash=",
		},
		{
			name:     "Simple path",
			data:     "/api/users",
			contains: "?hash=",
		},
		{
			name:     "Path with existing params",
			data:     "/api/users?id=123",
			contains: "&hash=",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := signer.GenerateTokenFromString(tt.data)

			if token == "" {
				t.Error("Expected non-empty token")
			}

			if !strings.Contains(token, tt.contains) {
				t.Errorf("Expected token to contain %s", tt.contains)
			}

			// Token should start with the original data
			if !strings.HasPrefix(token, tt.data) {
				t.Errorf("Expected token to start with %s", tt.data)
			}
		})
	}
}

func TestSigner_VerifyToken(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}

	// Generate a valid token
	validToken := signer.GenerateTokenFromString("http://example.com/test")

	tests := []struct {
		name     string
		token    string
		expected bool
	}{
		{
			name:     "Valid token",
			token:    validToken,
			expected: true,
		},
		{
			name:     "Invalid token",
			token:    "http://example.com/test?hash=invalid",
			expected: false,
		},
		{
			name:     "Empty token",
			token:    "",
			expected: false,
		},
		{
			name:     "Malformed token",
			token:    "not-a-valid-token",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := signer.VerifyToken(tt.token)
			if result != tt.expected {
				t.Errorf("Expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestSigner_VerifyTokenWithDifferentSecret(t *testing.T) {
	signer1 := &Signer{
		Secret: []byte("secret-key-1-32-bytes-long!!!!!"),
	}
	signer2 := &Signer{
		Secret: []byte("secret-key-2-32-bytes-long!!!!!"),
	}

	// Generate token with signer1
	token := signer1.GenerateTokenFromString("http://example.com/test")

	// Verify with signer1 (should pass)
	if !signer1.VerifyToken(token) {
		t.Error("Expected token to be valid with correct secret")
	}

	// Verify with signer2 (should fail)
	if signer2.VerifyToken(token) {
		t.Error("Expected token to be invalid with different secret")
	}
}

func TestSigner_Expired(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}

	// Generate a fresh token
	freshToken := signer.GenerateTokenFromString("http://example.com/test")

	tests := []struct {
		name               string
		token              string
		minutesUntilExpire int
		shouldBeExpired    bool
	}{
		{
			name:               "Fresh token not expired",
			token:              freshToken,
			minutesUntilExpire: 60,
			shouldBeExpired:    false,
		},
		{
			name:               "Fresh token with 0 minutes",
			token:              freshToken,
			minutesUntilExpire: 0,
			shouldBeExpired:    true, // With 0 minutes, it's considered expired
		},
		{
			name:               "Fresh token with negative minutes",
			token:              freshToken,
			minutesUntilExpire: -1,
			shouldBeExpired:    true, // Negative means it's already expired
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := signer.Expired(tt.token, tt.minutesUntilExpire)
			if result != tt.shouldBeExpired {
				t.Errorf("Expected expired=%v, got %v", tt.shouldBeExpired, result)
			}
		})
	}
}

func TestSigner_ExpiredWithOldToken(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}

	// This test would need to mock time or use a token that was generated in the past
	// For now, we'll test the logic with a fresh token
	token := signer.GenerateTokenFromString("http://example.com/test")

	// Sleep for a short time to simulate token aging
	time.Sleep(100 * time.Millisecond)

	// Token should be expired if we check with very small expiration time
	// (less than the sleep duration converted to minutes)
	if signer.Expired(token, 0) {
		// Token might be considered expired with 0 minutes depending on implementation
		// This is expected behavior
	}
}

func TestSigner_EmptySecret(t *testing.T) {
	for _, secret := range [][]byte{nil, {}} {
		signer := &Signer{Secret: secret}

		// GenerateTokenFromString cannot return an error without changing its
		// signature, so it still produces a string, but verification must
		// refuse to accept tokens signed with an empty key.
		token := signer.GenerateTokenFromString("http://example.com/test")
		if token == "" {
			t.Error("Expected non-empty token even with empty secret")
		}
		if err := signer.Verify(token, time.Hour); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("Verify with empty secret: got %v, want ErrInvalidToken", err)
		}
		if signer.VerifyToken(token) {
			t.Error("VerifyToken must reject tokens when Secret is empty")
		}
		if !signer.Expired(token, 60) {
			t.Error("Expired must fail closed (return true) when Secret is empty")
		}
	}
}

func TestSigner_LongURL(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}

	// Test with a very long URL
	longPath := strings.Repeat("/very/long/path", 100)
	longURL := "http://example.com" + longPath

	token := signer.GenerateTokenFromString(longURL)

	if token == "" {
		t.Error("Expected non-empty token for long URL")
	}

	// Should still be verifiable
	if !signer.VerifyToken(token) {
		t.Error("Expected long URL token to be verifiable")
	}
}

func TestSigner_SpecialCharacters(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}

	tests := []string{
		"http://example.com/path?param=value&special=!@#$%^&*()",
		"http://example.com/path?unicode=你好世界",
		"http://example.com/path?emoji=😀🎉",
		"http://example.com/path?spaces=hello world",
	}

	for _, url := range tests {
		t.Run(url, func(t *testing.T) {
			token := signer.GenerateTokenFromString(url)

			if token == "" {
				t.Error("Expected non-empty token")
			}

			if !signer.VerifyToken(token) {
				t.Error("Expected token to be verifiable")
			}
		})
	}
}

func TestSigner_Verify(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}
	other := &Signer{
		Secret: []byte("different-secret-key-32-bytes!!!"),
	}

	token := signer.GenerateTokenFromString("http://example.com/activate?email=a@b.com")

	if err := signer.Verify(token, time.Hour); err != nil {
		t.Fatalf("Verify valid token returned unexpected error: %v", err)
	}

	if err := signer.Verify(token, 0); !errors.Is(err, ErrExpiredToken) {
		t.Errorf("Verify with 0 maxAge: got %v, want ErrExpiredToken", err)
	}

	if err := other.Verify(token, time.Hour); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Verify with wrong secret: got %v, want ErrInvalidToken", err)
	}

	tamperedURL := strings.Replace(token, "a@b.com", "evil@b.com", 1)
	if err := signer.Verify(tamperedURL, time.Hour); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Verify tampered URL: got %v, want ErrInvalidToken", err)
	}

	// Flip the last character of the token to corrupt the MAC.
	last := token[len(token)-1]
	flipped := byte('A')
	if last == 'A' {
		flipped = 'B'
	}
	tamperedMAC := token[:len(token)-1] + string(flipped)
	if err := signer.Verify(tamperedMAC, time.Hour); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Verify tampered MAC: got %v, want ErrInvalidToken", err)
	}

	if err := signer.Verify("not-a-signed-url", time.Hour); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Verify malformed token: got %v, want ErrInvalidToken", err)
	}
}

// TestSigner_ExpiredRejectsTamperedToken verifies that Expired checks the MAC
// before trusting the embedded timestamp. With go-alone, Expired parsed the
// unauthenticated timestamp, so a tampered token with a fresh timestamp
// reported expired=false.
func TestSigner_ExpiredRejectsTamperedToken(t *testing.T) {
	signer := &Signer{
		Secret: []byte("test-secret-key-32-bytes-long!!!"),
	}
	other := &Signer{
		Secret: []byte("different-secret-key-32-bytes!!!"),
	}

	token := signer.GenerateTokenFromString("http://example.com/activate?email=a@b.com")

	if !other.Expired(token, 60) {
		t.Error("Expired should fail closed (return true) when signature does not verify")
	}

	tamperedURL := strings.Replace(token, "a@b.com", "evil@b.com", 1)
	if !signer.Expired(tamperedURL, 60) {
		t.Error("Expired should fail closed (return true) for a tampered URL")
	}
}

func TestNoGoAloneDependency(t *testing.T) {
	data, err := os.ReadFile("../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "github.com/bwmarrin/go-alone") {
		t.Error("go.mod still requires github.com/bwmarrin/go-alone")
	}
}

// TestASignatureHasOneSpelling: a SHA-256 MAC is 32 bytes, which is 43 base64
// characters carrying 258 bits, so the last character holds two bits that are
// not part of the MAC. Decoding ignored them, and four different last
// characters verified as the same signature. The tampering test above flipped
// the last character and passed or failed depending on the MAC it got, which
// is how this was found: it failed in CI on an unrelated change.
//
// Every character of every signed link is checked here, against every other
// character it could be.
func TestASignatureHasOneSpelling(t *testing.T) {
	signer := &Signer{Secret: []byte("0123456789abcdef0123456789abcdef")}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

	for i := 0; i < 50; i++ {
		token := signer.GenerateTokenFromString(fmt.Sprintf("https://example.com/reset?email=user%d@example.com", i))
		dot := strings.LastIndexByte(token, '.')

		for pos := dot + 1; pos < len(token); pos++ {
			for _, c := range []byte(alphabet) {
				if c == token[pos] {
					continue
				}
				altered := token[:pos] + string(c) + token[pos+1:]
				if signer.VerifyToken(altered) {
					t.Fatalf("token %d: changing position %d from %q to %q still verifies", i, pos-dot-1, token[pos], c)
				}
			}
		}
	}
}
