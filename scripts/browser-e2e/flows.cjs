// Drives a generated tjo app in headless Chromium the way a user does, under
// whatever Content-Security-Policy the app sends. curl and httptest run no
// JavaScript and enforce no CSP, which is how #246 shipped: in production the
// make auth forms could not be submitted at all, and every check was green.
//
// Any CSP violation, console error, uncaught page error, or 4xx/5xx response
// for a page or an asset fails the run.
//
// Run through npx so neither the framework nor the app gains a dependency:
//
//	npx -y -p playwright@VERSION -c \
//	  'NODE_PATH="$(dirname "$(command -v playwright)")/.." node flows.cjs'
//
// Environment:
//
//	E2E_BASE_URL   the app, e.g. http://localhost:4111 (required)
//	E2E_MAIL_DIR   where smtpsink writes messages (required)
//	E2E_TEMPLATE   default, blog, saas, api, shop or inertia (selects the starter's pages)
//	E2E_CHROMIUM   a Chromium binary to use instead of Playwright's own
//	E2E_ARTIFACTS  where to write a screenshot when a step fails
"use strict";

const fs = require("fs");
const path = require("path");
const { chromium } = require("playwright");

const base = must("E2E_BASE_URL").replace(/\/$/, "");
const mailDir = must("E2E_MAIL_DIR");
const template = process.env.E2E_TEMPLATE || "default";
const artifacts = process.env.E2E_ARTIFACTS || "";

const email = "ada@example.com";
const password = "correct horse battery staple";
const newPassword = "another long passphrase 42";

function must(name) {
  const v = process.env[name];
  if (!v) {
    console.error(`${name} is required`);
    process.exit(2);
  }
  return v;
}

// problems collects everything the browser reports that a user would hit.
const problems = [];

function watch(page) {
  page.on("console", (msg) => {
    if (msg.type() !== "error") return;
    // Chromium asks for /favicon.ico on its own, on some page loads and not
    // others, though no page links to it; the 404 for that is not something
    // the app references, and counting it would make the job flaky.
    if (browserFavicon(msg.location().url)) return;
    problems.push(`console error on ${page.url()}: ${msg.text()}`);
  });
  page.on("pageerror", (err) => problems.push(`uncaught error on ${page.url()}: ${err.message}`));
  page.on("response", (res) => {
    // The same favicon request, should a Chromium report its response too.
    if (res.status() === 404 && browserFavicon(res.url())) return;
    if (res.status() >= 400) {
      problems.push(`${res.status()} ${res.request().resourceType()} ${res.url()}`);
    }
  });
  page.on("requestfailed", (req) => {
    problems.push(`request failed: ${req.resourceType()} ${req.url()} (${req.failure()?.errorText})`);
  });
}

function browserFavicon(url) {
  try {
    const u = new URL(url);
    return u.origin === base && u.pathname === "/favicon.ico";
  } catch {
    return false;
  }
}

// The browser reports CSP violations to the console as errors, but only some
// kinds; securitypolicyviolation fires for every blocked script, handler,
// style and javascript: URL, so it is the one to trust.
const cspProbe = `
  document.addEventListener("securitypolicyviolation", (e) => {
    console.error("CSP violation: " + e.violatedDirective + " blocked " + (e.blockedURI || "inline") +
      (e.sourceFile ? " at " + e.sourceFile + ":" + e.lineNumber : ""));
  });
`;

let stepName = "";
async function step(name, fn) {
  stepName = name;
  const before = problems.length;
  let failure = null;
  try {
    await fn();
  } catch (err) {
    failure = err;
  }
  // Give late console messages and subresources a moment to land.
  await currentPage.waitForLoadState("networkidle").catch(() => {});
  const fresh = problems.slice(before);
  if (failure || fresh.length) {
    // What the browser saw comes first: a blocked script is usually the
    // reason the step's own expectation failed.
    const lines = fresh.slice();
    if (failure) lines.push(failure.message.replace(`${name}: `, ""));
    throw new Error(`${name}:\n  ${lines.join("\n  ")}`);
  }
  console.log(`ok   ${name}`);
}

let currentPage;
let registerMails = 0;

// submit clicks the form's own submit control, the way a user does. Pressing
// Enter is not equivalent: a form without a submit button and with more than
// one text field is not submitted by Enter at all.
async function submit(page, formSelector) {
  const form = page.locator(formSelector).first();
  const control = form.locator('button[type="submit"], input[type="submit"], button:not([type]), a[onclick]').last();
  await control.click();
}

async function expectPath(page, want, why) {
  await page.waitForURL((u) => new URL(u).pathname === want, { timeout: 5000 }).catch(() => {});
  const got = new URL(page.url()).pathname;
  if (got !== want) throw new Error(`${stepName}: expected to be on ${want} ${why}, still on ${got}`);
}

// mailTo waits for the next message to the address and returns the first
// link in it that starts with the app's base URL and contains the path.
async function linkFromMail(sinceCount, pathPart) {
  for (let i = 0; i < 50; i++) {
    const files = fs.existsSync(mailDir) ? fs.readdirSync(mailDir).filter((f) => f.endsWith(".txt")).sort() : [];
    for (const f of files.slice(sinceCount)) {
      const text = fs.readFileSync(path.join(mailDir, f), "utf8");
      if (!text.includes(email)) continue;
      const m = text.match(new RegExp(escape(base) + escape(pathPart) + "[^\\s\"'<>]*"));
      if (m) return m[0].replace(/&amp;/g, "&");
    }
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`${stepName}: no mail to ${email} with a ${pathPart} link arrived in ${mailDir}`);
}

function mailCount() {
  return fs.existsSync(mailDir) ? fs.readdirSync(mailDir).filter((f) => f.endsWith(".txt")).length : 0;
}

function escape(s) {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

// linksResolve follows every same-origin link on the current page with the
// page's own cookies and fails on any 4xx or 5xx. A main page that renders
// fine but whose primary call to action is a 404 is as broken to a user as a
// page that does not render. /logout is skipped: it would end the session.
async function linksResolve(page) {
  const hrefs = await page.$$eval("a[href]", (as) => as.map((a) => a.getAttribute("href")));
  const seen = new Set();
  for (const href of hrefs) {
    if (!href || !href.startsWith("/") || href.startsWith("//")) continue;
    const target = href.split("#")[0];
    if (!target || target === "/logout" || seen.has(target)) continue;
    seen.add(target);
    const res = await page.request.get(base + target, { maxRedirects: 5 });
    if (res.status() >= 400) {
      problems.push(`${res.status()} link ${target} on ${new URL(page.url()).pathname}`);
    }
  }
}

// signedIn reports whether the session is authenticated, through a page that
// make auth always generates and that sends anonymous visitors to /login.
async function signedIn(page) {
  await page.goto(base + "/user/2fa/setup");
  return new URL(page.url()).pathname === "/user/2fa/setup";
}

async function signIn(page, pass) {
  await page.goto(base + "/login");
  await page.fill('input[name="email"]', email);
  await page.fill('input[name="password"]', pass);
  await submit(page, 'form:has(input[name="password"])');
  await page.waitForURL((u) => new URL(u).pathname !== "/login", { timeout: 5000 }).catch(() => {});
  if (new URL(page.url()).pathname === "/login") {
    throw new Error(`${stepName}: submitting the login form left the browser on /login`);
  }
  if (!(await signedIn(page))) throw new Error(`${stepName}: not signed in after logging in`);
}

(async () => {
  const browser = await chromium.launch({
    executablePath: process.env.E2E_CHROMIUM || undefined,
    headless: true,
  });
  const context = await browser.newContext();
  await context.addInitScript(cspProbe);
  const page = await context.newPage();
  currentPage = page;
  watch(page);

  let failed = false;
  try {
    await step("home page", async () => {
      await page.goto(base + "/");
    });

    await step("register", async () => {
      const mails = mailCount();
      await page.goto(base + "/register");
      await page.fill('input[name="first_name"]', "Ada");
      await page.fill('input[name="last_name"]', "Lovelace");
      await page.fill('input[name="email"]', email);
      await page.fill('input[name="password"]', password);
      await page.fill('input[name="verify_password"]', password);
      await submit(page, 'form:has(input[name="verify_password"])');
      await expectPath(page, "/login", "after registering");
      registerMails = mails;
    });

    await step("activate through the mailed link", async () => {
      const link = await linkFromMail(registerMails, "/activate-account");
      await page.goto(link);
      await expectPath(page, "/login", "after activating");
    });

    await step("anonymous visitor is sent to log in", async () => {
      if (await signedIn(page)) throw new Error("signed in before logging in");
    });

    await step("log in", async () => {
      await signIn(page, password);
    });

    if (template === "saas") {
      await step("saas dashboard after logging in", async () => {
        await page.goto(base + "/dashboard");
        await expectPath(page, "/dashboard", "when signed in");
        await linksResolve(page);
      });
    }
    if (template === "blog") {
      await step("blog posts after logging in", async () => {
        await page.goto(base + "/posts");
        await expectPath(page, "/posts", "when signed in");
        await linksResolve(page);
        await page.goto(base + "/posts/new");
        await expectPath(page, "/posts/new", "as the blog's author");
        await page.fill('input[name="title"]', "Written in the browser");
        await page.fill('input[name="slug"]', "written-in-the-browser");
        await page.fill('textarea[name="content"]', "Posted through the form under the production CSP.");
        await submit(page, 'form[action="/posts"][method="POST"]');
        await expectPath(page, "/posts", "after publishing a post");
        const post = await page.$$eval('a[href^="/posts/"]', (as) =>
          as.filter((a) => a.textContent.includes("Written in the browser")).map((a) => a.getAttribute("href"))[0]);
        if (!post) throw new Error(`${stepName}: the new post is not in the list`);
        await page.goto(base + post);
        await linksResolve(page);
      });
    }

    if (template === "shop") {
      await step("shop catalogue, cart and admin panel after logging in", async () => {
        await page.goto(base + "/products");
        await expectPath(page, "/products", "when browsing the catalogue");
        await linksResolve(page);
        const product = await page.$$eval('a[href^="/products/"]', (as) => as.map((a) => a.getAttribute("href"))[0]);
        if (!product) throw new Error(`${stepName}: the seeded catalogue lists no products`);
        await page.goto(base + product);
        await submit(page, 'form[action="/cart/items"]');
        await expectPath(page, "/cart", "after adding to the cart");
        await linksResolve(page);
        await page.goto(base + "/admin");
        await expectPath(page, "/admin/", "as the admin user");
        await linksResolve(page);
      });
    }

    if (template === "inertia") {
      await step("inertia tasks page, validation error prop, create, partial reload, toggle, and delete", async () => {
        await page.goto(base + "/tasks");
        await expectPath(page, "/tasks", "when signed in");
        await page.locator('input[name="title"]').waitFor({ state: "visible", timeout: 5000 });
        await linksResolve(page);

        // Submit empty title: validate.Errors flashes back across 303 into props.errors.title.
        await submit(page, 'form.task-form');
        const fieldErr = page.locator(".field-error");
        await fieldErr.waitFor({ state: "visible", timeout: 5000 });
        if ((await fieldErr.textContent()).trim() === "") {
          throw new Error(`${stepName}: expected a validation error message for empty title`);
        }

        // Create a valid task through Inertia XHR + X-CSRF-Token.
        await page.fill('input[name="title"]', "Ship Inertia starter");
        await submit(page, 'form.task-form');
        await page.locator(".task-item", { hasText: "Ship Inertia starter" }).waitFor({ state: "visible", timeout: 5000 });

        // Partial reload button refreshes stats.
        await page.getByRole("button", { name: "Refresh stats" }).click();
        await page.locator('[data-testid="task-stats"]', { hasText: "0 of 1 completed" }).waitFor({ state: "visible", timeout: 5000 });

        // PATCH toggle (302 -> 303) marks the task done.
        await page.locator(".task-item", { hasText: "Ship Inertia starter" }).getByRole("button", { name: "Done" }).click();
        await page.locator('[data-testid="task-stats"]', { hasText: "1 of 1 completed" }).waitFor({ state: "visible", timeout: 5000 });

        // DELETE (302 -> 303) removes the task.
        await page.locator(".task-item", { hasText: "Ship Inertia starter" }).getByRole("button", { name: "Delete" }).click();
        await page.locator('[data-testid="task-stats"]', { hasText: "0 of 0 completed" }).waitFor({ state: "visible", timeout: 5000 });
      });
    }

    await step("log out", async () => {
      await page.goto(base + "/logout");
      if (await signedIn(page)) throw new Error("still signed in after logging out");
    });

    let resetMails = 0;
    await step("forgot password", async () => {
      resetMails = mailCount();
      await page.goto(base + "/forgot-password");
      await page.fill('input[name="email"]', email);
      await submit(page, 'form:has(input[name="email"])');
      await page.waitForURL((u) => new URL(u).pathname !== "/forgot-password", { timeout: 5000 }).catch(() => {});
      if (new URL(page.url()).pathname === "/forgot-password") {
        throw new Error("submitting the forgot-password form left the browser on /forgot-password");
      }
    });

    await step("reset the password through the mailed link", async () => {
      const link = await linkFromMail(resetMails, "/reset-password");
      await page.goto(link);
      await page.fill('input[name="password"]', newPassword);
      await page.fill('input[name="verify_password"]', newPassword);
      await submit(page, 'form:has(input[name="verify_password"])');
      await expectPath(page, "/login", "after resetting the password");
    });

    await step("log in with the new password", async () => {
      await signIn(page, newPassword);
    });
  } catch (err) {
    failed = true;
    console.error(`FAIL ${err.message}`);
    if (artifacts) {
      fs.mkdirSync(artifacts, { recursive: true });
      await page.screenshot({ path: path.join(artifacts, `${template}-failure.png`), fullPage: true }).catch(() => {});
    }
  }
  await browser.close();
  process.exit(failed ? 1 : 0);
})();

