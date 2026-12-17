package sanitize

import (
	"strings"
	"testing"
)

func TestHTML(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Script tag",
			input:    "<script>alert('XSS')</script>",
			expected: "",
		},
		{
			name:     "JavaScript protocol",
			input:    "<a href='javascript:alert(1)'>Click</a>",
			expected: "Click",
		},
		{
			name:     "Event handlers",
			input:    "<img src=x onerror=alert(1) onclick=alert(2)>",
			expected: "",
		},
		{
			name:     "Normal text",
			input:    "This is normal text",
			expected: "This is normal text",
		},
		{
			name:     "Mixed content",
			input:    "Hello <b>world</b>!",
			expected: "Hello world!",
		},
		{
			name:     "SVG XSS",
			input:    "<svg onload=alert(1)>",
			expected: "",
		},
		{
			name:     "Uppercase script",
			input:    "<SCRIPT>alert('XSS')</SCRIPT>",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HTML(tt.input); got != tt.expected {
				t.Errorf("HTML(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestRichText(t *testing.T) {
	in := `<p>Hello <b>world</b></p><script>alert(1)</script><a href="javascript:evil()">bad</a>`
	got := RichText(in)

	if !strings.Contains(got, "<p>Hello <b>world</b></p>") {
		t.Errorf("expected safe formatting to be preserved, got %q", got)
	}
	if strings.Contains(got, "<script") || strings.Contains(got, "javascript:") {
		t.Errorf("expected dangerous markup to be stripped, got %q", got)
	}
}
