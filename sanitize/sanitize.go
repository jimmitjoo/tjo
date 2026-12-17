// Package sanitize provides opt-in HTML sanitization backed by bluemonday.
//
// This lives in its own package rather than on the root tjo.Validation type so
// applications that do not accept rich HTML do not pull bluemonday and its
// HTML/CSS parser dependencies into their binary.
package sanitize

import "github.com/microcosm-cc/bluemonday"

// Policies are safe for concurrent use once constructed; building them once
// avoids allocating and compiling rules on every call.
var (
	strictPolicy = bluemonday.StrictPolicy()
	ugcPolicy    = bluemonday.UGCPolicy()
)

// HTML strips all HTML tags from value, leaving only plain text.
func HTML(value string) string {
	return strictPolicy.Sanitize(value)
}

// RichText allows safe formatting markup (headings, emphasis, links, lists)
// while removing scripts, iframes, and event handlers.
func RichText(value string) string {
	return ugcPolicy.Sanitize(value)
}
