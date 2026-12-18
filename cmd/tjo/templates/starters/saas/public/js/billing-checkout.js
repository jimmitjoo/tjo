(function () {
    var form = document.getElementById("billing-confirm-form");
    if (!form || typeof Stripe === "undefined") {
        return;
    }
    var pk = form.dataset.publishableKey;
    var clientSecret = form.dataset.clientSecret;
    if (!pk || !clientSecret) {
        return;
    }
    var stripe = Stripe(pk);
    var elements = stripe.elements({ clientSecret: clientSecret });
    var paymentElement = elements.create("payment");
    paymentElement.mount("#payment-element");

    form.addEventListener("submit", function (e) {
        e.preventDefault();
        var submitBtn = document.getElementById("payment-submit");
        var errEl = document.getElementById("payment-error");
        submitBtn.disabled = true;
        errEl.classList.add("hidden");
        errEl.textContent = "";

        var returnURL = new URL(form.dataset.returnUrl, window.location.origin).toString();
        stripe.confirmPayment({
            elements: elements,
            confirmParams: { return_url: returnURL }
        }).then(function (result) {
            if (result.error) {
                errEl.textContent = result.error.message || "Payment failed.";
                errEl.classList.remove("hidden");
                submitBtn.disabled = false;
            }
        });
    });
})();
