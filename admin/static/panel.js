// The admin panel's script, served from {mount}/_static/panel.js so it runs
// under a production script-src 'self'. Every screen loads it, the ops
// dashboard and custom pages included, and nothing in a template calls it:
// it listens for what the markup declares.
(function () {
  "use strict";

  // A browser without SubmitEvent.submitter (Safari before 15.4, Chrome
  // before 81, Firefox before 75) does not say which button sent a form, so
  // the last submit control activated is remembered instead. Captured, so it
  // is recorded before anything else sees the click; a browser fires one for
  // the default button on Enter too. Spent by the next submit, so a stale
  // button never answers for a later one.
  var lastSubmitter = null;
  document.addEventListener("click", function (event) {
    var control = event.target && event.target.closest ? event.target.closest("button, input") : null;
    lastSubmitter = control && control.form && (control.type === "submit" || control.type === "image") ? control : null;
  }, true);

  // data-confirm asks before a form is sent. On a submit button it is that
  // button's question (one form, several actions, one of them a delete); on
  // the form it is asked whatever sent it, so a form sent with Enter, which
  // can have no submitter, still asks the form's question.
  // The text arrives as an attribute, escaped by html/template there, and is
  // never interpolated into script.
  document.addEventListener("submit", function (event) {
    var form = event.target;
    var submitter = event.submitter;
    if (submitter === undefined) {
      submitter = lastSubmitter && lastSubmitter.form === form ? lastSubmitter : null;
    }
    lastSubmitter = null;

    if (event.defaultPrevented) {
      return;
    }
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
