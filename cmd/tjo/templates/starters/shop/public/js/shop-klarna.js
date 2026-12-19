// The pay page's Klarna widget. The page's policy allows Klarna's scripts
// and frames there only; this file is served from the shop itself, so no
// inline script is needed. Klarna's SDK calls window.klarnaAsyncCallback
// once it has loaded, which may be before or after this file runs.
(function () {
    var form = document.getElementById("shop-klarna-form");
    if (!form) {
        return;
    }
    var token = form.dataset.clientToken;
    var button = document.getElementById("shop-klarna-submit");
    var error = document.getElementById("shop-klarna-error");
    var ready = false;

    function fail(message) {
        error.textContent = message;
        error.hidden = false;
        button.disabled = false;
    }

    function start() {
        if (ready || typeof Klarna === "undefined" || !token) {
            return;
        }
        ready = true;
        Klarna.Payments.init({ client_token: token });
        Klarna.Payments.load({ container: "#shop-klarna-container" }, {}, function (res) {
            if (!res.show_form) {
                fail("Klarna cannot be used for this order.");
                button.disabled = true;
            }
        });
    }

    form.addEventListener("submit", function (e) {
        e.preventDefault();
        if (!ready) {
            fail("Klarna has not loaded yet. Try again in a moment.");
            return;
        }
        button.disabled = true;
        error.hidden = true;
        Klarna.Payments.authorize({}, {}, function (res) {
            if (res.approved && res.authorization_token) {
                // The shop places the order with the token: a plain form
                // post, with the page's CSRF token.
                document.getElementById("shop-klarna-token").value = res.authorization_token;
                form.submit();
                return;
            }
            if (res.show_form === false) {
                fail("Klarna did not accept the payment. Nothing was charged.");
                button.disabled = true;
                return;
            }
            fail("The payment was not completed. You can try again.");
        });
    });

    var previous = window.klarnaAsyncCallback;
    window.klarnaAsyncCallback = function () {
        if (typeof previous === "function") {
            previous();
        }
        start();
    };
    start();
})();
