package admin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scriptHarness runs panel.js against a stub DOM: enough document, window
// and element to dispatch the events it listens for and see what it did.
// It is not a browser, and it does not need to be: what is under test is the
// script's own decisions (which question, from where, and whether the submit
// went ahead), not the browser's event plumbing.
const scriptHarness = `
"use strict";
const fs = require("fs");
const vm = require("vm");

const listeners = {};
const byId = {};
const boxes = [];
let asked = [];
let answer = true;

function element(attrs, parent) {
  return {
    attrs: attrs || {},
    parentElement: parent || null,
    hasAttribute(name) { return Object.prototype.hasOwnProperty.call(this.attrs, name); },
    getAttribute(name) { return this.hasAttribute(name) ? this.attrs[name] : null; },
    closest(selector) {
      const name = selector.replace(/^\[|\]$/g, "");
      for (let el = this; el; el = el.parentElement) {
        if (el.hasAttribute(name)) return el;
      }
      return null;
    },
    _listeners: {},
    addEventListener(type, fn) { (this._listeners[type] = this._listeners[type] || []).push(fn); },
  };
}

const sandbox = {
  window: { confirm(message) { asked.push(message); return answer; } },
  document: {
    readyState: "interactive",
    addEventListener(type, fn) { (listeners[type] = listeners[type] || []).push(fn); },
    getElementById(id) { return byId[id] || null; },
    querySelectorAll(selector) {
      if (selector !== "#bulk input[name=ids]") throw new Error("unexpected selector " + selector);
      return boxes;
    },
  },
};

byId.all = element({ id: "all" });
boxes.push(element({ name: "ids" }), element({ name: "ids" }));
byId["column-filters"] = element({ id: "column-filters" });

vm.runInNewContext(fs.readFileSync(process.argv[2], "utf8"), sandbox, { filename: "panel.js" });

function submit(form, submitter, alreadyPrevented) {
  asked = [];
  const event = {
    type: "submit", target: form, submitter: submitter,
    defaultPrevented: !!alreadyPrevented,
    preventDefault() { this.defaultPrevented = true; this.prevented = true; },
  };
  (listeners.submit || []).forEach((fn) => fn(event));
  return { asked: asked.slice(), prevented: !!event.prevented };
}

const results = {};
function check(name, got, want) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) results[name] = "got " + g + ", want " + w;
}

const bulk = element({ id: "bulk" });
const del = element({ "data-confirm": "Delete the selected records?" }, bulk);
const touch = element({}, bulk);
const confirmed = element({ "data-confirm": "Delete this Article?" });

answer = false;
check("cancelled button question", submit(bulk, del), { asked: ["Delete the selected records?"], prevented: true });
answer = true;
check("accepted button question", submit(bulk, del), { asked: ["Delete the selected records?"], prevented: false });
check("button without a question", submit(bulk, touch), { asked: [], prevented: false });

answer = false;
check("Enter on a confirmed form (no submitter)", submit(confirmed, undefined), { asked: ["Delete this Article?"], prevented: true });
check("Enter on a confirmed form (null submitter)", submit(confirmed, null), { asked: ["Delete this Article?"], prevented: true });
check("plain button in a confirmed form", submit(confirmed, element({}, confirmed)), { asked: ["Delete this Article?"], prevented: true });
check("button question wins over the form's", submit(confirmed, element({ "data-confirm": "Mine?" }, confirmed)), { asked: ["Mine?"], prevented: true });
check("unconfirmed form", submit(bulk, undefined), { asked: [], prevented: false });
check("already prevented", submit(confirmed, undefined, true), { asked: [], prevented: false });
check("empty question asks nothing", submit(element({ "data-confirm": "" }), undefined), { asked: [], prevented: false });

const link = element({ "data-opens": "column-filters" });
const label = element({}, link);
(listeners.click || []).forEach((fn) => fn({ type: "click", target: label }));
check("data-opens opens its details", byId["column-filters"].open, true);
(listeners.click || []).forEach((fn) => fn({ type: "click", target: element({}) }));

byId.all.checked = true;
(byId.all._listeners.change || []).forEach((fn) => fn({ type: "change", target: byId.all }));
check("select all ticks every box", boxes.map((b) => b.checked), [true, true]);
byId.all.checked = false;
(byId.all._listeners.change || []).forEach((fn) => fn({ type: "change", target: byId.all }));
check("select all unticks every box", boxes.map((b) => b.checked), [false, false]);

process.stdout.write(JSON.stringify(results));
process.exit(Object.keys(results).length ? 1 : 0);
`

// The panel's script, run under node against a stub DOM. Skipped where there
// is no node; the CSP scan and the router tests cover the markup it reads.
func TestPanelScriptBehaviour(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "panel.js")
	if err := os.WriteFile(script, static["panel.js"].body, 0o600); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(dir, "harness.js")
	if err := os.WriteFile(harness, []byte(scriptHarness), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := exec.Command(node, harness, script).CombinedOutput()
	if err != nil {
		t.Fatalf("panel.js misbehaves: %v\n%s", err, strings.TrimSpace(string(out)))
	}
}
