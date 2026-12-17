package urlsigner

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"time"
)

var (
	// ErrInvalidToken is returned when a signed URL is malformed or its MAC
	// does not match the signer's secret.
	ErrInvalidToken = errors.New("urlsigner: invalid or tampered token")

	// ErrExpiredToken is returned when a signed URL's signature is valid but
	// its embedded timestamp is older than the allowed age.
	ErrExpiredToken = errors.New("urlsigner: token has expired")
)

type Signer struct {
	Secret []byte
}

// GenerateTokenFromString appends a timestamped HMAC-SHA256 signature to data
// as a `hash` query parameter.
func (s *Signer) GenerateTokenFromString(data string) string {
	sep := "?hash="
	if strings.Contains(data, "?") {
		sep = "&hash="
	}

	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(time.Now().UnixNano()))
	tsPart := base64.RawURLEncoding.EncodeToString(tsBuf[:])

	signed := data + sep + tsPart
	macPart := base64.RawURLEncoding.EncodeToString(computeMAC(s.Secret, signed))

	return signed + "." + macPart
}

// Verify authenticates token with a constant-time HMAC check and then enforces
// maxAge against its embedded timestamp. Prefer Verify over separate calls to
// VerifyToken and Expired so callers cannot forget one of the checks.
func (s *Signer) Verify(token string, maxAge time.Duration) error {
	ts, err := s.verifyAndTimestamp(token)
	if err != nil {
		return err
	}
	if maxAge <= 0 || time.Since(ts) >= maxAge {
		return ErrExpiredToken
	}
	return nil
}

// VerifyToken reports whether token carries a valid HMAC signature produced by
// this signer. It does not check token age; call Verify (or also check Expired)
// when links should time out.
func (s *Signer) VerifyToken(token string) bool {
	_, err := s.verifyAndTimestamp(token)
	return err == nil
}

// Expired reports whether token is older than minutesUntilExpire minutes.
//
// Unlike the previous go-alone implementation, this verifies the signature
// before inspecting the timestamp, so a tampered or malformed token fails
// closed and is reported as expired.
func (s *Signer) Expired(token string, minutesUntilExpire int) bool {
	return s.Verify(token, time.Duration(minutesUntilExpire)*time.Minute) != nil
}

func (s *Signer) verifyAndTimestamp(token string) (time.Time, error) {
	// Refuse an empty secret: HMAC-SHA256 with a zero-length key is well-defined
	// and lets anyone mint a valid link. GenerateTokenFromString cannot return
	// an error without breaking its signature, so failing verification is where
	// this control lives.
	if len(s.Secret) == 0 {
		return time.Time{}, ErrInvalidToken
	}

	dot := strings.LastIndexByte(token, '.')
	if dot <= 0 || dot == len(token)-1 {
		return time.Time{}, ErrInvalidToken
	}

	signed := token[:dot]
	macPart := token[dot+1:]

	// Strict: the last of the 43 characters carries two bits that are not part
	// of the MAC, and a lenient decode ignores them, so four spellings of each
	// signature verified. One signed link must have one spelling.
	gotMAC, err := strictBase64.DecodeString(macPart)
	if err != nil || len(gotMAC) != sha256.Size {
		return time.Time{}, ErrInvalidToken
	}

	if !hmac.Equal(gotMAC, computeMAC(s.Secret, signed)) {
		return time.Time{}, ErrInvalidToken
	}

	idx := strings.LastIndex(signed, "hash=")
	if idx < 1 || (signed[idx-1] != '?' && signed[idx-1] != '&') {
		return time.Time{}, ErrInvalidToken
	}

	tsBytes, err := strictBase64.DecodeString(signed[idx+len("hash="):])
	if err != nil || len(tsBytes) != 8 {
		return time.Time{}, ErrInvalidToken
	}

	return time.Unix(0, int64(binary.BigEndian.Uint64(tsBytes))), nil
}

// strictBase64 decodes what GenerateTokenFromString encodes and nothing else.
var strictBase64 = base64.RawURLEncoding.Strict()

func computeMAC(secret []byte, message string) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}
