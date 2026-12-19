// The admin panel's script, served from {mount}/_static/panel.js so it runs
// under a production script-src 'self'. Every screen loads it, the ops
// dashboard and custom pages included, and nothing in a template calls it:
// it listens for what the markup declares.
(function () {
  "use strict";

  // data-confirm asks before a form is sent. On a submit button it is that
  // button's question (one form, several actions, one of them a delete); on
  // the form it is asked whatever sent it. A form sent with Enter can have no
  // submitter, so the form's own question is the fallback, never nothing.
  // The text arrives as an attribute, escaped by html/template there, and is
  // never interpolated into script.
  document.addEventListener("submit", function (event) {
    if (event.defaultPrevented) {
      return;
    }
    var form = event.target;
    var submitter = event.submitter;
    var message = null;
    if (submitter && submitter.hasAttribute("data-confirm")) {
      message = submitter.getAttribute("data-confirm");
    } else if (form && form.hasAttribute && form.hasAttribute("data-confirm")) {
      message = form.getAttribute("data-confirm");
    }
    if (message && !window.confirm(message)) {
      event.preventDefault();
    }
  });

  // data-opens="<id>" on a link opens the <details> with that id before the
  // browser follows the link to it: the list's "filter by column".
  document.addEventListener("click", function (event) {
    var link = event.target && event.target.closest ? event.target.closest("[data-opens]") : null;
    if (!link) {
      return;
    }
    var details = document.getElementById(link.getAttribute("data-opens"));
    if (details) {
      details.open = true;
    }
  });

  // The list's header checkbox (id="all") ticks every row's in the bulk form.
  function selectAll() {
    var all = document.getElementById("all");
    if (!all) {
      return;
    }
    all.addEventListener("change", function () {
      document.querySelectorAll("#bulk input[name=ids]").forEach(function (box) {
        box.checked = all.checked;
      });
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", selectAll);
  } else {
    selectAll();
  }
})();
