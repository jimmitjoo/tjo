// Package htmx reads the headers htmx sends with a request and sets the ones
// it reads from a response (#176). It is plain functions over net/http, opt
// in, and depends on nothing but the standard library.
//
// A handler that serves a page and a part of it at one URL answers an htmx
// request with the part, through render's Block, and says the response
// varies by the request header:
//
//	htmx.Vary(w) // the page and its block share this URL
//	if htmx.IsRequest(r) {
//	    return render.Block(w, r, "contacts", "rows", data)
//	}
//	return render.Page(w, r, "contacts", data)
//
// Under the production CSP (script-src 'self', style-src 'self'), serve htmx
// from public/js, turn off the <style> it injects for indicators with
// <meta name="htmx-config" content='{"includeIndicatorStyles":false}'>, and
// listen for htmx:* events in a script file instead of hx-on attributes,
// which are evaluated code. docs/frontend.md has the whole setup.
package htmx

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// IsRequest reports whether htmx sent the request (HX-Request: true).
func IsRequest(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// IsBoosted reports whether the request comes from an hx-boost link or form.
func IsBoosted(r *http.Request) bool { return r.Header.Get("HX-Boosted") == "true" }

// IsHistoryRestore reports whether htmx asks for a page missing from its
// history cache: answer with the whole page.
func IsHistoryRestore(r *http.Request) bool {
	return r.Header.Get("HX-History-Restore-Request") == "true"
}

// Target is the id of the element the response will be swapped into, if it
// has one.
func Target(r *http.Request) string { return r.Header.Get("HX-Target") }

// TriggerName is the name of the element that sent the request, if it has
// one; TriggerID its id.
func TriggerName(r *http.Request) string { return r.Header.Get("HX-Trigger-Name") }
func TriggerID(r *http.Request) string   { return r.Header.Get("HX-Trigger") }

// CurrentURL is the browser's URL when the request was sent. It comes from
// the client: use it to choose what to render, never to authorize.
func CurrentURL(r *http.Request) string { return r.Header.Get("HX-Current-URL") }

// Vary says the response depends on HX-Request, so a cache keeps the page
// and its fragment apart. It adds to Vary and keeps what is there. Call it
// before branching on IsRequest, so the page says it as well as the block.
func Vary(w http.ResponseWriter) { addVary(w.Header(), "HX-Request") }

func addVary(h http.Header, name string) {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), name) {
				return
			}
		}
	}
	h.Add("Vary", name)
}

// ErrBadHeaderValue is a value a header cannot carry: net/http would drop
// it without a word, so it is refused here.
var ErrBadHeaderValue = errors.New("htmx: a header value cannot contain CR, LF or NUL")

func set(w http.ResponseWriter, name, value string) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return ErrBadHeaderValue
	}
	w.Header().Set(name, value)
	return nil
}

// Redirect has htmx load url as a full page (HX-Redirect).
func Redirect(w http.ResponseWriter, url string) error { return set(w, "HX-Redirect", url) }

// Location has htmx fetch url and swap it in without a full reload, as a
// boosted link would (HX-Location).
func Location(w http.ResponseWriter, url string) error { return set(w, "HX-Location", url) }

// PushURL puts url in the browser's history (HX-Push-Url); ReplaceURL
// replaces the current entry (HX-Replace-Url). "false" leaves it as it is.
func PushURL(w http.ResponseWriter, url string) error    { return set(w, "HX-Push-Url", url) }
func ReplaceURL(w http.ResponseWriter, url string) error { return set(w, "HX-Replace-Url", url) }

// Refresh has the browser reload the whole page (HX-Refresh).
func Refresh(w http.ResponseWriter) { w.Header().Set("HX-Refresh", "true") }

// Retarget swaps the response into the elements a CSS selector names, in
// place of the request's target (HX-Retarget).
func Retarget(w http.ResponseWriter, selector string) error {
	return set(w, "HX-Retarget", selector)
}

// Reswap changes how the response is swapped in, such as "outerHTML" or
// "beforeend" (HX-Reswap).
func Reswap(w http.ResponseWriter, swap string) error { return set(w, "HX-Reswap", swap) }

// Reselect picks the part of the response to swap in by a CSS selector
// (HX-Reselect).
func Reselect(w http.ResponseWriter, selector string) error {
	return set(w, "HX-Reselect", selector)
}

// Trigger has htmx fire these events on the target when the response
// arrives (HX-Trigger), each with its detail: nil fires an event with none.
// TriggerAfterSwap and TriggerAfterSettle fire them after the swap and
// after the settle.
func Trigger(w http.ResponseWriter, events map[string]any) error {
	return trigger(w, "HX-Trigger", events)
}
func TriggerAfterSwap(w http.ResponseWriter, events map[string]any) error {
	return trigger(w, "HX-Trigger-After-Swap", events)
}
func TriggerAfterSettle(w http.ResponseWriter, events map[string]any) error {
	return trigger(w, "HX-Trigger-After-Settle", events)
}

func trigger(w http.ResponseWriter, name string, events map[string]any) error {
	if len(events) == 0 {
		return nil
	}
	b, err := json.Marshal(events) // map keys sorted: the header is stable
	if err != nil {
		return err
	}
	return set(w, name, string(b))
}
