// The pay page's Stripe Payment Element. The page's policy allows Stripe's
// scripts and frames there only; this file is served from the shop itself,
// so no inline script is needed.
(function () {
    var form = document.getElementById("shop-pay-form");
    if (!form || typeof Stripe === "undefined") {
        return;
    }
    var key = form.dataset.publishableKey;
    var secret = form.dataset.clientSecret;
    if (!key || !secret) {
        return;
    }
    var stripe = Stripe(key);
    var elements = stripe.elements({ clientSecret: secret });
    elements.create("payment").mount("#shop-payment-element");

    form.addEventListener("submit", function (e) {
        e.preventDefault();
        var button = document.getElementById("shop-payment-submit");
        var error = document.getElementById("shop-payment-error");
        button.disabled = true;
        error.hidden = true;
        error.textContent = "";
        stripe.confirmPayment({
            elements: elements,
            confirmParams: { return_url: form.dataset.returnUrl }
        }).then(function (result) {
            // On success Stripe sends the browser to return_url, the order.
            if (result.error) {
                error.textContent = result.error.message || "The payment did not go through.";
                error.hidden = false;
                button.disabled = false;
            }
        });
    });
})();
