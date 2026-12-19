package csphtml

import "testing"

func TestCheckEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		blocked bool
	}{
		{"plain inline script", `<script>x()</script>`, true},
		{"upper-case SCRIPT", `<SCRIPT>x()</SCRIPT>`, true},
		{"module script", `<script type="module">x()</script>`, true},
		{"external script", `<script src="/public/x.js"></script>`, false},
		{"external script, spaces around =", `<script src = "/public/x.js"></script>`, false},
		{"inline script with data-src attr", `<script data-src="x">x()</script>`, true},
		{"onclick", `<button onclick="x()">`, true},
		{"ONCLICK with spaces", `<button ONCLICK = "x()">`, true},
		{"unquoted onload", `<img src=x onload=x()>`, true},
		{"newline before =", "<body onload\n=\"x()\">", true},
		{"slash-separated handler", `<img/onerror="x()" src=x>`, true},
		{"query string onboarding=1", `<a href="/x?onboarding=1">`, false},
		{"javascript: href", `<a href="javascript:void(0)">`, true},
		{"JavaScript: href", `<a href="JavaScript:x()">`, true},
		{"entity-encoded javascript:", `<a href="javascript&colon;x()">`, true},
		{"tab-split javascript:", "<a href=\"java\tscript:x()\">", true},
		{"inline style attribute", `<div style="color:red">`, true},
		{"inline <style> block", `<style>.a{}</style>`, true},
		{"handler after template action", `<button {{if .Confirm}}onclick="return confirm('x')">`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Check(tc.body)
			if (len(got) > 0) != tc.blocked {
				t.Fatalf("Check(%q) = %v, want blocked=%v", tc.body, got, tc.blocked)
			}
		})
	}
}
