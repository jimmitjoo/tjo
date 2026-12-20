package validate_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jimmitjoo/tjo/validate"
)

type benchSignup struct {
	Name     string `json:"name" validate:"required,min=2,max=80"`
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required,min=12"`
	Plan     string `json:"plan" validate:"in=free|starter|pro"`
	Seats    int    `json:"seats" validate:"min=1,max=100"`
}

// BenchmarkTjoValidateStruct measures struct validation on a 5-field payload.
func BenchmarkTjoValidateStruct(b *testing.B) {
	v := validate.New()
	ctx := context.Background()
	in := benchSignup{
		Name:     "Ada Lovelace",
		Email:    "ada@example.com",
		Password: "correct-horse-battery-staple",
		Plan:     "pro",
		Seats:    10,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := v.Struct(ctx, &in); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkTjoValidateBindJSON measures strict JSON decoding + struct validation
// through validate.Bind.
func BenchmarkTjoValidateBindJSON(b *testing.B) {
	v := validate.New()
	payload := []byte(`{"name":"Ada Lovelace","email":"ada@example.com","password":"correct-horse-battery-staple","plan":"pro","seats":10}`)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if _, err := validate.Bind[benchSignup](v, req); err != nil {
			b.Fatal(err)
		}
	}
}
