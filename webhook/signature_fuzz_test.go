package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

var fuzzNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// A header the fuzzer makes up never verifies, and a signature made with the
// secret verifies only for the exact id, payload and secret it was made for
// (#181).
func FuzzVerifySignature(f *testing.F) {
	f.Add("evt_1", []byte(`{"a":1}`), "t=1780315200,v1=00", "s3cret")
	f.Add("", []byte{}, "", "")
	f.Add("evt_2", []byte("x"), "t=,v1=,t=1,v1=zz", "k")
	f.Add("e", []byte("y"), "t=99999999999999999999,v1=ab", "k")
	f.Fuzz(func(t *testing.T, id string, payload []byte, header, secret string) {
		err := VerifySignature(id, payload, header, 5*time.Minute, fuzzNow, secret)
		if err == nil && header != Sign(id, payload, secret, fuzzNow) && !validFor(id, payload, header, secret) {
			t.Fatalf("a made-up header verified: id %q header %q", id, header)
		}

		if secret == "" || id == "" || len(id) != len(bytes.TrimSpace([]byte(id))) {
			return
		}
		good := Sign(id, payload, secret, fuzzNow)
		if err := VerifySignature(id, payload, good, 5*time.Minute, fuzzNow, secret); err != nil {
			t.Fatalf("its own signature did not verify: %v", err)
		}
		if err := VerifySignature(id, append(append([]byte{}, payload...), 'x'), good, 5*time.Minute, fuzzNow, secret); err == nil {
			t.Fatal("a changed payload verified")
		}
		if err := VerifySignature(id+"x", payload, good, 5*time.Minute, fuzzNow, secret); err == nil {
			t.Fatal("another id verified")
		}
		if err := VerifySignature(id, payload, good, 5*time.Minute, fuzzNow, secret+"x"); err == nil {
			t.Fatal("another secret verified")
		}
		if err := VerifySignature(id, payload, good, 5*time.Minute, fuzzNow.Add(time.Hour), secret); err == nil {
			t.Fatal("a signature an hour old verified")
		}
		if err := VerifySignature(id, payload, good, 5*time.Minute, fuzzNow.Add(-time.Hour), secret); err == nil {
			t.Fatal("a signature an hour in the future verified")
		}
	})
}

// validFor says whether header carries the real MAC for some timestamp, which
// the fuzzer can only produce by copying it; it is what verifying means.
func validFor(id string, payload []byte, header, secret string) bool {
	ts, sigs, err := parseTimestampedSignature(header)
	if err != nil || secret == "" {
		return false
	}
	want, _ := hex.DecodeString(computeIDTimestampHMAC(id, ts, payload, secret))
	for _, s := range sigs {
		if got, err := hex.DecodeString(s); err == nil && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}

// The built-in verifiers refuse whatever headers the fuzzer sends, and never
// panic on them.
func FuzzVerifiers(f *testing.F) {
	f.Add([]byte(`{"id":"evt_1","type":"x"}`), "t=1780315200,v1=00", "sha256=00", "evt_1")
	f.Add([]byte(""), "", "", "")
	f.Add([]byte(`{"id":"evt_9","type":"charge.succeeded","data":{}}`), "", "", "")
	f.Add([]byte(`{"id":`), "v1=,t=", "sha256=", " ")
	f.Fuzz(func(t *testing.T, body []byte, sig, hub, id string) {
		r := httptest.NewRequest("POST", "/hook", bytes.NewReader(body))
		r.Header.Set(SignatureHeader, sig)
		r.Header.Set(EventIDHeader, id)
		r.Header.Set("Stripe-Signature", sig)
		r.Header.Set("X-Hub-Signature-256", hub)
		for name, v := range map[string]Verifier{"hmac": HMACVerifier("s3cret"), "stripe": StripeVerifier("s3cret"), "github": GitHubVerifier("s3cret")} {
			if _, err := v.Verify(r, body, fuzzNow); err == nil && !forged(name, body, sig, hub, id) {
				t.Fatalf("%s verified a made-up signature: sig %q hub %q", name, sig, hub)
			}
		}

		// Each verifier takes the real signature over this body, and refuses
		// it over another body.
		mac := hmac.New(sha256.New, []byte("s3cret"))
		mac.Write(body)
		real := httptest.NewRequest("POST", "/hook", bytes.NewReader(body))
		real.Header.Set(SignatureHeader, Sign("evt_1", body, "s3cret", fuzzNow))
		real.Header.Set(EventIDHeader, "evt_1")
		real.Header.Set("Stripe-Signature", SignStripe(body, "s3cret", fuzzNow))
		real.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		other := append(append([]byte{}, body...), '!')
		for name, v := range map[string]Verifier{"hmac": HMACVerifier("s3cret"), "stripe": StripeVerifier("s3cret"), "github": GitHubVerifier("s3cret")} {
			if _, err := v.Verify(real, other, fuzzNow); err == nil {
				t.Fatalf("%s verified a signature over another body", name)
			}
			_, err := v.Verify(real, body, fuzzNow)
			if name == "stripe" && errors.Is(err, ErrMissingEventID) {
				if id, _ := extractJSONEventMeta(body); id == "" {
					continue // Stripe's event ID is in the body, and this one has none
				}
			}
			if err != nil {
				t.Fatalf("%s refused its own signature: %v", name, err)
			}
		}
	})
}

// forged reports whether the fuzzer happened to send the real signature.
func forged(name string, body []byte, sig, hub, id string) bool {
	switch name {
	case "github":
		mac := hmac.New(sha256.New, []byte("s3cret"))
		mac.Write(body)
		return hub == "sha256="+hex.EncodeToString(mac.Sum(nil))
	case "hmac":
		return validFor(id, body, sig, "s3cret")
	}
	ts, sigs, err := parseTimestampedSignature(sig)
	if err != nil {
		return false
	}
	want := computeTimestampHMAC(ts, body, "s3cret")
	for _, s := range sigs {
		if s == want {
			return true
		}
	}
	return false
}
