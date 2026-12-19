package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"io/fs"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
)

// The shop starter is a template name like the others: accepted by tjo new,
// and named in the message a wrong name gets.
func TestShopIsAStarterTemplate(t *testing.T) {
	if !validTemplates["shop"] {
		t.Fatal(`validTemplates has no "shop"`)
	}
	err := doNew("demo", "no-such-template", "")
	if err == nil || !strings.Contains(err.Error(), "shop") {
		t.Fatalf("an unknown template's error does not list shop: %v", err)
	}
}

// env.inject.txt adds the variables a starter reads to the generated .env.
// A variable the .env already has keeps its value, and applying the starter
// twice does not write a variable twice: godotenv takes the last of two, so a
// duplicate would silently undo an edit made above it.
func TestStarterEnvInjectAddsMissingVariablesOnce(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("DATABASE_TYPE", "sqlite")

	if err := os.WriteFile(".env", []byte("APP_NAME=demo\nSHOP_CURRENCY=EUR\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".env.example", []byte("APP_NAME=myapp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".gitignore", []byte("/vendor\n.env"), 0o644); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := applyStarterTemplate("shop", "demo"); err != nil {
			t.Fatalf("applyStarterTemplate(shop): %v", err)
		}
	}

	raw, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	env := string(raw)

	if n := strings.Count(env, "\nSHOP_ADMIN_USER_IDS="); n != 1 {
		t.Errorf("SHOP_ADMIN_USER_IDS= appears %d times in .env, want 1:\n%s", n, env)
	}
	if n := strings.Count(env, "SHOP_CURRENCY="); n != 1 {
		t.Errorf("SHOP_CURRENCY= appears %d times in .env, want 1 (the existing one):\n%s", n, env)
	}
	if !strings.Contains(env, "SHOP_CURRENCY=EUR") {
		t.Errorf("the existing SHOP_CURRENCY=EUR was changed:\n%s", env)
	}
	if _, err := os.Stat("env.inject.txt"); !os.IsNotExist(err) {
		t.Errorf("env.inject.txt was copied into the project (stat err %v)", err)
	}

	// The example a new clone starts from lists them too.
	example, err := os.ReadFile(".env.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"SHOP_ADMIN_USER_IDS=", "SHOP_SUPPORT_USER_IDS=", "SHOP_WAREHOUSE_USER_IDS=", "SHOP_CURRENCY=SEK", "SHOP_MEDIA_DIR="} {
		if n := strings.Count(string(example), key); n != 1 {
			t.Errorf("%s appears %d times in .env.example, want 1:\n%s", key, n, example)
		}
	}

	// Uploaded images are data, not source.
	ignore, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(ignore), "/vendor\n.env\n") || strings.Count(string(ignore), "\n/storage/media/\n") != 1 {
		t.Errorf(".gitignore = %q, want /storage/media/ added once after what was there", ignore)
	}
	if _, err := os.Stat("gitignore.inject.txt"); !os.IsNotExist(err) {
		t.Errorf("gitignore.inject.txt was copied into the project (stat err %v)", err)
	}
}

// A shop view must work under the production policy, script-src 'self' and
// style-src 'self': no inline script, no event handler attributes and no
// inline styles, or the page silently loses them in production while it
// works under the relaxed DEBUG policy. Mail views are read in a mail
// client, not under the page's policy, and mail clients need inline styles:
// there styles are allowed and scripts are not, of any kind.
func TestShopViewsNeedNoInlineScriptOrStyle(t *testing.T) {
	inlineScript := regexp.MustCompile(`(?i)<script(\s[^>]*)?>`)
	handler := regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	styleAttr := regexp.MustCompile(`(?i)\sstyle\s*=`)

	checked := 0
	err := fs.WalkDir(templateFS, "templates/starters/shop/views", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := templateFS.ReadFile(p)
		if err != nil {
			return err
		}
		checked++
		src := string(data)
		mail := strings.HasPrefix(p, "templates/starters/shop/views/mail/")
		for _, tag := range inlineScript.FindAllString(src, -1) {
			if mail || !strings.Contains(tag, "src=") {
				t.Errorf("%s has an inline script: %s", p, tag)
			}
		}
		if m := handler.FindString(src); m != "" {
			t.Errorf("%s has an event handler attribute: %q", p, m)
		}
		if mail {
			return nil
		}
		if m := styleAttr.FindString(src); m != "" {
			t.Errorf("%s has an inline style attribute: %q", p, m)
		}
		if strings.Contains(strings.ToLower(src), "<style") {
			t.Errorf("%s has an inline <style> block", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no shop views found; this test checks nothing")
	}
}

// The pay page's script is a file of the shop's own, which the pay page's
// policy and the production policy both allow: no secret key, and nothing
// inline, reaches the browser.
func TestShopPayScriptIsAFileWithoutSecrets(t *testing.T) {
	for _, name := range []string{"shop-pay.js", "shop-klarna.js"} {
		js, err := templateFS.ReadFile("templates/starters/shop/public/js/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"sk_", "whsec_", "KLARNA_", "eval(", "innerHTML"} {
			if strings.Contains(string(js), bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
	view, err := templateFS.ReadFile("templates/starters/shop/views/shop/pay.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"shop-pay.js", "shop-klarna.js"} {
		if !strings.Contains(string(view), `<script src="/public/js/`+script+`" defer></script>`) {
			t.Errorf("pay.html does not load %s", script)
		}
	}
}

// TestShopStarterBuildsAndPassesItsTests scaffolds the shop starter against
// this checkout of the framework, then builds, vets and runs its tests with
// -race, which go through the application's own routes(). The binary then
// migrates and seeds twice each: the second run of both has nothing to do
// and must still succeed, which is what a deploy that runs them every time
// needs.
func TestShopStarterBuildsAndPassesItsTests(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain")
	}

	work, appDir := scaffoldStarterForTest(t, "shop", "sqlite")

	runGo := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = appDir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	bin := filepath.Join(work, "demo-bin")
	runGo("build", "-o", bin, ".")
	runGo("vet", "./...")
	out := runGo("test", "-race", "-count=1", "-v", "./...")
	if strings.Contains(out, "--- SKIP") {
		t.Errorf("a generated shop test skipped on SQLite:\n%s", out)
	}
	for _, want := range []string{
		"--- PASS: TestCartAcceptsOnlyBoundedLines",
		"--- PASS: TestPriceCartTakesPricesAndVATFromTheDatabase",
		"--- PASS: TestSeedTwiceCreatesTheCatalogueOnce",
		"--- PASS: TestAddToCartIgnoresAPostedPrice",
		"--- PASS: TestMediaServesOnlyGeneratedVariants",
		"--- PASS: TestAdminRefusesAnonymousOutsidersAndDeletes",
		"--- PASS: TestAdminUploadsAnImageAndSetsStock",
		"--- PASS: TestAPaidOrdersReceiptIsMailedAndOnlyItsSessionDownloadsIt",
		"--- PASS: TestCheckoutWithoutMailOrSellerDoesNotStart",
		"--- PASS: TestAdminSendsAReceiptThatHasNotGoneOut",
		"--- PASS: TestAdminSaysWhyAReceiptWasNotSent",
		"--- PASS: TestThePayPageLoadsTheKlarnaWidgetUnderKlarnasPolicyOnly",
		"--- PASS: TestTheKlarnaTokenPaysTheOrder",
		"--- PASS: TestARefusedKlarnaTokenChargesNothingAndOtherSessionsGet404",
		"--- PASS: TestKlarnaNotificationsNeedTheirToken",
		"--- PASS: TestThePayPageOfAnOrderInKlarnasReviewOffersNoWidget",
		"--- PASS: TestASecondKlarnaTokenWhileOneIsPlacedWaits",
		"--- PASS: TestAdminFulfilsAndRefundsOrders",
		"--- PASS: TestStripeARefundSettledWhileAnotherCallJudgedIsNotReviewed",
		"--- PASS: TestKlarnaARefundSettledWhileAnotherCallJudgedIsNotReviewed",
		"--- PASS: TestStripeAnEarlierFailedRefundDoesNotReviewARacedRetry",
		"--- PASS: TestKlarnaARefusedRefundThenARacedRetryIsRefunded",
		"--- PASS: TestStripeAPartialRefundThatFailsAfterAnotherSucceededGoesToReview",
		"--- PASS: TestStripeALowerRefundTotalLeavesARefundedOrderRefunded",
		"--- PASS: TestStripeARefundThatFailsWhileItsSuccessIsJudgedGoesToReview",
		"--- PASS: TestStripeAStaleSuccessDoesNotTakeAFailedRefundOutOfReview",
		"--- PASS: TestTheWarehouseCannotReadAnOrdersEmailAnywhere",
		"--- PASS: TestNobodySeesAnOrdersSecrets",
		"--- PASS: TestTheWarehouseMayNotChangeAPrice",
		"--- PASS: TestEveryAdminScreenPassesTheCSPScanForEveryRole",
		"--- PASS: TestEveryRoleGetsOnlyWhatItsPolicyAllows",
		"--- PASS: TestStaffRolesComeFromTheirOwnLists",
		"--- PASS: TestAnOrdersCustomerIsShownToWhoMayReadCustomers",
		"--- PASS: TestSupportEditsACustomersNotesButNotItsEmail",
		"--- PASS: TestAnAdminAddsAVariantFromItsProduct",
		"--- PASS: TestPlaceOrderLinksOneCustomerPerEmail",
		"--- PASS: TestPlaceOrderFoldsOnlyASCIILetters",
		"--- PASS: TestAdminOffersWhatTheStatusAllows",
		"--- PASS: TestEachOrderActionThroughThePanel",
		"--- PASS: TestACancelTheProviderRefusesIsAProblem",
		"--- PASS: TestARefundUnderWayIsNotOfferedAgain",
		"--- PASS: TestBulkMarkSentSendsThePaidAndSkipsTheRest",
		"--- PASS: TestProductBulkPublishReindexesOnce",
		"--- PASS: TestVariantBulkDeactivate",
		"--- PASS: TestTheOrderActionsPageIsGone",
		"--- PASS: TestSetPublishedReindexesOnce",
		"--- PASS: TestDeactivateVariantsTakesThemOffSale",
		"--- PASS: TestAnOrderUnderAnotherSpellingOfItsKeyIsFiledUnderItsOwn",
		"--- PASS: TestRefundsClickedTogetherAreOneRefundAndOneOk",
		"--- PASS: TestIssueRefundSaysWhetherThisCallMadeIt",
		"--- PASS: TestTheClickAfterAnAbandonedClaimMakesTheRefund",
		"--- PASS: TestIssueRefundCalledTogetherSaysMadeOnce",
		"--- PASS: TestAClickOvertakenAfterItsClaimDidNotMakeTheRefund",
		"--- PASS: TestAClickThatLostTheClaimAsksNothing",
		"--- PASS: TestAnAttemptThatCannotBeReadIsAnError",
		"--- PASS: TestAnOrdersScreenSaysWhereItsRefundAndReceiptAre",
		"--- PASS: TestAnOrdersScreenOffersWhatItsStatusAllows",
		"--- PASS: TestTheShopsRefusalIsSaidInItsWords",
		"--- PASS: TestTheCatalogueBulkActionsThatTakeThingsOffSaleAskFirst",
		"--- PASS: TestTheOrderFiltersWorkForEachRole",
		"--- PASS: TestOnlyAnAdminExportsAndSeesTheButton",
		"--- PASS: TestAnOrderExportNeutralisesEmailsAndKeepsMinorUnits",
		"--- PASS: TestTheOrderFiltersAndExportOnEveryDatabase",
		"--- PASS: TestTheDashboardShowsEachRoleItsCards",
		"--- PASS: TestTheDashboardCardsOnEveryDatabase",
		"--- PASS: TestTheDashboardCardsKeepThePanelsTimeZone",
		"--- PASS: TestTheRevenueCardIsKeptForAMinute",
		"--- PASS: TestTheOrdersListForTheCardsDayHasTheCardsOrders",
		"--- PASS: TestOrdersTodayJustAfterLocalMidnight",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not in the test output", want)
		}
	}

	media := filepath.Join(work, "media")
	for _, sub := range []string{"migrate", "migrate", "seed", "seed"} {
		cmd := exec.Command(bin, sub)
		cmd.Dir = appDir
		cmd.Env = append(os.Environ(), "SHOP_MEDIA_DIR="+media)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("demo %s failed: %v\n%s", sub, err, out)
		}
	}
}

// The shop mails receipts, so it registers the email module in bootstrap.go
// as tjo make auth does; make auth run afterwards finds it there.
func TestShopStarterRegistersTheEmailModule(t *testing.T) {
	_, appDir := scaffoldStarterForTest(t, "shop", "sqlite")
	raw, err := os.ReadFile(filepath.Join(appDir, "bootstrap.go"))
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`app\.New\(path[^)]*email\.NewModule\(\)`)
	if !call.Match(raw) || !strings.Contains(string(raw), `"github.com/jimmitjoo/tjo/email"`) {
		t.Fatalf("bootstrap.go does not pass email.NewModule() to app.New:\n%s", raw)
	}
	again, err := registerEmailModule(raw)
	if err != nil || string(again) != string(raw) {
		t.Errorf("make auth after the shop would change bootstrap.go again: %v", err)
	}
}

// scaffoldStarterForTest generates template on SQLite into a temporary
// directory, with a go.mod that points at this checkout. It returns the
// temporary directory and the application inside it.
// scaffoldStarterForTest generates the demo project from template for
// dbType, against this checkout of the framework, and changes into it.
func scaffoldStarterForTest(t *testing.T, template, dbType string) (work, appDir string) {
	t.Helper()

	framework, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	rootGoSum, err := os.ReadFile(filepath.Join(framework, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	rootGoMod, err := os.ReadFile(filepath.Join(framework, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	work = t.TempDir()
	appDir = filepath.Join(work, "demo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatal(err)
	}
	env := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "demo")
	env = strings.ReplaceAll(env, "${KEY}", "0123456789abcdef0123456789abcdef")
	env = strings.ReplaceAll(env, "DATABASE_TYPE=", "DATABASE_TYPE="+dbType)
	env = strings.ReplaceAll(env, "DATABASE_NAME=", "DATABASE_NAME=demo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}

	// Reuse the framework's whole require block, as TestMakeAuthGeneratedTestsRun
	// does, so every transitive requirement (the email module's goquery and
	// its old x/net among them) matches CI's module cache under GOPROXY=off.
	gomod := strings.Replace(string(rootGoMod), "module github.com/jimmitjoo/tjo", "module demo", 1) +
		"\nrequire github.com/jimmitjoo/tjo v0.0.0\n" +
		"\nreplace github.com/jimmitjoo/tjo => " + framework + "\n"
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "go.sum"), rootGoSum, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_TYPE", dbType)
	origAppURL := appUrl
	appUrl = "demo"
	t.Cleanup(func() { appUrl = origAppURL })

	t.Chdir(appDir)
	updateSource()
	if err := applyStarterTemplate(template, "demo"); err != nil {
		t.Fatalf("applyStarterTemplate(%s): %v", template, err)
	}
	return work, appDir
}

// TestShopMigrationsApplyOnExternalDBs runs the shop's migrations up, down
// and up again, in the order tjo new numbers them, on SQLite and, when their
// TJO_TEST_*_DSN variables are set, against real PostgreSQL, MySQL and
// MariaDB servers (MariaDB uses the MySQL files). It inserts a product and a
// variant to prove the defaults the admin panel and the storefront rely on,
// and checks that the customers migration links the orders already placed,
// one customer per address in any letter case, and goes back cleanly.
func TestShopMigrationsApplyOnExternalDBs(t *testing.T) {
	cases := []struct {
		name, envKey, driver, dialect string
	}{
		{"sqlite", "", "sqlite", "sqlite"},
		{"postgres", "TJO_TEST_POSTGRES_DSN", "pgx", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mysql", "mysql"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dsn string
			if tc.envKey == "" {
				dsn = filepath.Join(t.TempDir(), "shop.db")
			} else {
				dsn = strings.TrimSpace(os.Getenv(tc.envKey))
				if dsn == "" {
					t.Skipf("%s not set", tc.envKey)
				}
				dsn = isolatedTestDB(t, tc.dialect, dsn)
			}
			db, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if tc.driver == "sqlite" {
				db.SetMaxOpenConns(1)
			}

			read := func(name, dir string) string {
				t.Helper()
				b, err := templateFS.ReadFile("templates/starters/shop/migrations/" + name + "." + tc.dialect + "." + dir + ".sql")
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			run := func(raw string) {
				t.Helper()
				for _, stmt := range strings.Split(raw, ";") {
					if stmt = strings.TrimSpace(stmt); stmt == "" {
						continue
					}
					if _, err := db.Exec(stmt); err != nil {
						t.Fatalf("exec %q: %v", stmt, err)
					}
				}
			}
			ph := func(n int) string {
				if tc.dialect == "postgres" {
					return "$" + string(rune('0'+n))
				}
				return "?"
			}
			count := func(query string) int {
				t.Helper()
				var n int
				if err := db.QueryRow(query).Scan(&n); err != nil {
					t.Fatalf("%s: %v", query, err)
				}
				return n
			}

			// In the order tjo new numbers them, which is by name: the
			// customers migration alters orders, so it comes last.
			migrations := []string{"create_shop_orders", "create_shop_tables", "create_shop_zcustomers"}
			up := func(names ...string) {
				for _, name := range names {
					run(read(name, "up"))
				}
			}
			down := func(names ...string) {
				for i := len(names) - 1; i >= 0; i-- {
					run(read(names[i], "down"))
				}
			}

			// In a database of its own, so down drops nothing anybody else
			// made: on PostgreSQL it cascades to their foreign keys.
			up(migrations[:2]...)
			// Folded in ASCII only, as PlaceOrder folds: Kim and kim are one
			// customer, and É and é, ß and ss, or the Kelvin sign and K are
			// two, on every database.
			emails := []string{"Kim@Example.com", "kim@example.com", "ada@example.com",
				"\u00c9VA@example.com", "\u00e9va@example.com", "stra\u00dfe@example.de", "strasse@example.de", "\u212Aim@example.com",
				// Every ASCII capital, A and Z too, is folded.
				"ABCDEFGHIJKLMNOPQRSTUVWXYZ@x.com"}
			foldASCII := func(s string) string {
				b := []byte(s)
				for i, c := range b {
					if 'A' <= c && c <= 'Z' {
						b[i] = c + 'a' - 'A'
					}
				}
				return string(b)
			}
			for i, email := range emails {
				if _, err := db.Exec("INSERT INTO orders (public_id, checkout_key, email, currency, total_minor, vat_minor, expires_at) VALUES ("+
					ph(1)+", "+ph(2)+", "+ph(3)+", 'SEK', 100, 20, 0)", "pid-"+string(rune('a'+i)), "ck-"+string(rune('a'+i)), email); err != nil {
					t.Fatalf("insert order: %v", err)
				}
			}
			linked := func() {
				t.Helper()
				if n := count("SELECT COUNT(*) FROM customers"); n != len(emails)-1 {
					t.Errorf("%d customers for %d addresses, want %d", n, len(emails)-1, len(emails)-1)
				}
				if n := count("SELECT COUNT(*) FROM orders WHERE customer_id IS NULL"); n != 0 {
					t.Errorf("%d orders are linked to no customer", n)
				}
				rows, err := db.Query("SELECT orders.email, customers.email FROM orders JOIN customers ON customers.id = orders.customer_id")
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var order, customer string
					if err := rows.Scan(&order, &customer); err != nil {
						t.Fatal(err)
					}
					if customer != foldASCII(order) {
						t.Errorf("the order from %q is linked to the customer %q, want %q", order, customer, foldASCII(order))
					}
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
			}
			// The backfill run again finds every address there and every
			// order linked: it adds and changes nothing.
			backfill := func() {
				t.Helper()
				for _, stmt := range strings.Split(read(migrations[2], "up"), ";") {
					if stmt = strings.TrimSpace(stmt); strings.Contains(stmt, "INSERT INTO customers") || strings.Contains(stmt, "UPDATE orders") {
						run(stmt)
					}
				}
			}

			up(migrations[2])
			linked()
			backfill()
			linked()
			if tc.dialect == "postgres" {
				// The whole migration, again: every statement of it is.
				up(migrations[2])
				linked()
			}
			down(migrations[2])
			if _, err := db.Exec("SELECT customer_id FROM orders"); err == nil {
				t.Error("orders.customer_id survived the customers migration's down")
			}
			if _, err := db.Exec("SELECT id FROM customers"); err == nil {
				t.Error("customers survived its migration's down")
			}
			up(migrations[2])
			linked()

			down(migrations...)
			up(migrations...)

			if _, err := db.Exec("INSERT INTO customers (email) VALUES ('kim@example.com')"); err != nil {
				t.Fatalf("insert customer: %v", err)
			}
			if _, err := db.Exec("INSERT INTO customers (email) VALUES ('kim@example.com')"); err == nil {
				t.Error("a second customer with the same address was accepted")
			}

			if _, err := db.Exec("INSERT INTO products (slug, name, vat_category) VALUES ("+ph(1)+", "+ph(2)+", "+ph(3)+")", "mug", "Mug", "standard"); err != nil {
				t.Fatalf("insert product: %v", err)
			}
			var id int64
			var imageKey string
			var published bool
			if err := db.QueryRow("SELECT id, image_key, published FROM products WHERE slug = "+ph(1), "mug").Scan(&id, &imageKey, &published); err != nil {
				t.Fatalf("read product: %v", err)
			}
			if imageKey != "" || published {
				t.Errorf("product defaults: image_key %q, published %v; want empty and false", imageKey, published)
			}
			if _, err := db.Exec("INSERT INTO product_variants (product_id, sku, name, price_minor) VALUES ("+ph(1)+", "+ph(2)+", "+ph(3)+", "+ph(4)+")", id, "MUG-1", "Standard", 12500); err != nil {
				t.Fatalf("insert variant: %v", err)
			}
			if _, err := db.Exec("INSERT INTO product_variants (product_id, sku, name, price_minor) VALUES ("+ph(1)+", "+ph(2)+", "+ph(3)+", "+ph(4)+")", id, "MUG-1", "Again", 100); err == nil {
				t.Error("a second variant with the same SKU was accepted")
			}
		})
	}
}

// tjo new numbers a starter's migrations in the order it walks their files,
// which is by name (#257). The customers migration alters orders, so its
// name must sort after create_shop_orders and create_shop_tables, for every
// database, whether up and down share a version or not.
func TestShopCustomersMigrationIsNumberedAfterTheOrders(t *testing.T) {
	for _, dbType := range []string{"sqlite", "postgres", "mysql"} {
		t.Run(dbType, func(t *testing.T) {
			_, appDir := scaffoldStarterForTest(t, "shop", dbType)
			entries, err := os.ReadDir(filepath.Join(appDir, "migrations"))
			if err != nil {
				t.Fatal(err)
			}
			type file struct {
				version int64
				name    string
			}
			var files []file
			for _, e := range entries {
				if !strings.HasSuffix(e.Name(), ".sql") {
					continue
				}
				v, name, ok := strings.Cut(e.Name(), "_")
				n, err := strconv.ParseInt(v, 10, 64)
				if !ok || err != nil {
					t.Fatalf("migration %s has no version", e.Name())
				}
				files = append(files, file{n, name})
			}
			last := func(stem string) int64 {
				var v int64
				for _, f := range files {
					if strings.HasPrefix(f.name, stem+".") && f.version > v {
						v = f.version
					}
				}
				if v == 0 {
					t.Fatalf("no %s migration for %s", stem, dbType)
				}
				return v
			}
			first := func(stem string) int64 {
				v := int64(math.MaxInt64)
				for _, f := range files {
					if strings.HasPrefix(f.name, stem+".") && f.version < v {
						v = f.version
					}
				}
				return v
			}
			customers := first("create_shop_zcustomers")
			for _, before := range []string{"create_shop_orders", "create_shop_tables"} {
				if last(before) >= customers {
					t.Errorf("the customers migration is numbered before %s", before)
				}
			}
		})
	}
}

// isolatedTestDB creates a PostgreSQL schema or a MySQL database with a name
// of its own for this run, drops it when the test ends, and returns a DSN
// for it. The test servers are shared with other runs and other packages
// (#255), so a test drops only what it made.
func isolatedTestDB(t *testing.T, dialect, dsn string) string {
	t.Helper()
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	name := "tjo_shop_test_" + hex.EncodeToString(suffix[:])

	exec := func(driver, stmt string) {
		t.Helper()
		db, err := sql.Open(driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	switch dialect {
	case "postgres":
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		exec("pgx", "CREATE SCHEMA "+name)
		t.Cleanup(func() { exec("pgx", "DROP SCHEMA IF EXISTS "+name+" CASCADE") })
		q := u.Query()
		q.Set("search_path", name)
		u.RawQuery = q.Encode()
		return u.String()
	case "mysql":
		cfg, err := mysqldriver.ParseDSN(dsn)
		if err != nil {
			t.Fatal(err)
		}
		exec("mysql", "CREATE DATABASE "+name)
		t.Cleanup(func() { exec("mysql", "DROP DATABASE IF EXISTS "+name) })
		cfg.DBName = name
		return cfg.FormatDSN()
	}
	t.Fatalf("no isolated database for %s", dialect)
	return ""
}

// The generated shop package's tests run on PostgreSQL, MySQL and MariaDB
// too, each in a project generated for that database. The router tests in
// the project's root package use tjotest, which is SQLite only, so they
// skip there; the domain code they call is what these runs cover.
func TestShopPackageTestsPassOnExternalDBs(t *testing.T) {
	// Every shop test makes and migrates its own database, which takes MySQL
	// minutes: CI runs this in its own step, without -short, so the -short
	// run of the whole module stays inside its timeout.
	if testing.Short() {
		t.Skip("slow on MySQL; CI runs it in its own step")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain")
	}
	cases := []struct{ name, envKey, dbType string }{
		{"postgres", "TJO_TEST_POSTGRES_DSN", "postgres"},
		{"mysql", "TJO_TEST_MYSQL_DSN", "mysql"},
		{"mariadb", "TJO_TEST_MARIADB_DSN", "mariadb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.envKey))
			if dsn == "" {
				t.Skipf("%s not set", tc.envKey)
			}
			_, appDir := scaffoldStarterForTest(t, "shop", tc.dbType)

			cmd := exec.Command("go", "test", "-count=1", "-v", "./shop/")
			cmd.Dir = appDir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off",
				"SHOP_TEST_DSN="+dsn, "SHOP_TEST_DATABASE_TYPE="+tc.dbType)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go test ./shop/ on %s failed: %v\n%s", tc.name, err, out)
			}
			if strings.Contains(string(out), "--- SKIP") {
				t.Errorf("a shop test skipped on %s:\n%s", tc.name, out)
			}
			for _, want := range []string{
				"--- PASS: TestPriceCartTakesPricesAndVATFromTheDatabase",
				"--- PASS: TestAddToCartChecksSaleAndStock",
				"--- PASS: TestSearchShowsOnlyPublishedProducts",
				"--- PASS: TestSeedTwiceCreatesTheCatalogueOnce",
				"--- PASS: TestPlaceOrderPricesFromTheDatabaseAndHoldsStock",
				"--- PASS: TestPlaceOrderLinksOneCustomerPerEmail",
				"--- PASS: TestPlaceOrderFoldsOnlyASCIILetters",
				"--- PASS: TestAnUnclearCreateNeverMakesASecondPayment",
				"--- PASS: TestASuccessDeliveredTwicePaysOnce",
				"--- PASS: TestALateSuccessRevivesACancelledOrderOrSendsItToReview",
				"--- PASS: TestAPaymentThatDoesNotMatchTheOrderGoesToReview",
				"--- PASS: TestCancelWaitsForTheProviderToConfirm",
				"--- PASS: TestTheSweepSyncsCancelsAndRenews",
				"--- PASS: TestARefundIsMadeOnceAndRefundsTheOrder",
				"--- PASS: TestSetPublishedReindexesOnce",
				"--- PASS: TestDeactivateVariantsTakesThemOffSale",
				"--- PASS: TestAnOrderUnderAnotherSpellingOfItsKeyIsFiledUnderItsOwn",
				"--- PASS: TestRefundsClickedTogetherAreOneRefundAndOneOk",
				"--- PASS: TestIssueRefundSaysWhetherThisCallMadeIt",
				"--- PASS: TestTheClickAfterAnAbandonedClaimMakesTheRefund",
				"--- PASS: TestIssueRefundCalledTogetherSaysMadeOnce",
				"--- PASS: TestAClickOvertakenAfterItsClaimDidNotMakeTheRefund",
				"--- PASS: TestAClickThatLostTheClaimAsksNothing",
				"--- PASS: TestAnAttemptThatCannotBeReadIsAnError",
				"--- PASS: TestAnOrdersScreenSaysWhereItsRefundAndReceiptAre",
				"--- PASS: TestAnOrdersScreenOffersWhatItsStatusAllows",
				"--- PASS: TestTheShopsRefusalIsSaidInItsWords",
				"--- PASS: TestTheCatalogueBulkActionsThatTakeThingsOffSaleAskFirst",
				"--- PASS: TestTheOrderFiltersAndExportOnEveryDatabase",
				"--- PASS: TestTheDashboardCardsOnEveryDatabase",
				"--- PASS: TestTheDashboardCardsKeepThePanelsTimeZone",
				"--- PASS: TestTheRevenueCardIsKeptForAMinute",
				"--- PASS: TestTheOrdersListForTheCardsDayHasTheCardsOrders",
				"--- PASS: TestOrdersTodayJustAfterLocalMidnight",
				"--- PASS: TestAPaymentCreatedForAnOrderCancelledMeanwhileIsNotAttached",
				"--- PASS: TestStripeAnUnansweredCreateIsCancelledAtExpiryWithoutAskingStripe",
				"--- PASS: TestStripeAFailedRefundLeavesTheOrderRefundable",
				"--- PASS: TestStripeARefusedRefundCanBeTriedAgain",
				"--- PASS: TestStripeARefusedCancelKeepsTheHoldUntilStripeLetsGo",
				"--- PASS: TestStripeTheLastUnitSellsOnce",
				"--- PASS: TestStripeACancelInTheSameSecondAsTheLastWriteIsNotLost",
				"--- PASS: TestStripeARefundThatFailsAfterSucceedingSendsTheOrderToReview",
				"--- PASS: TestStripeARefundSettledWhileAnotherCallJudgedIsNotReviewed",
				"--- PASS: TestStripeAnEarlierFailedRefundDoesNotReviewARacedRetry",
				"--- PASS: TestStripeAPartialRefundThatFailsAfterAnotherSucceededGoesToReview",
				"--- PASS: TestStripeALowerRefundTotalLeavesARefundedOrderRefunded",
				"--- PASS: TestStripeARefundThatFailsWhileItsSuccessIsJudgedGoesToReview",
				"--- PASS: TestStripeAStaleSuccessDoesNotTakeAFailedRefundOutOfReview",
				"--- PASS: TestStripeASlowCreateRacingACancel",
				"--- PASS: TestPayingAnOrderEnqueuesItsReceiptWithIt",
				"--- PASS: TestAReceiptIsSentOnceWithItsPDF",
				"--- PASS: TestAReceiptShowsTheSaleAsItWas",
				"--- PASS: TestAReceiptSentButNotMarkedIsNeverSentTwiceByItself",
				"--- PASS: TestConcurrentSendsOfAReceiptMailOnce",
				"--- PASS: TestALateSuccessSendsOneReceipt",
				"--- PASS: TestTheReceiptJobRunsFromTheQueue",
				"--- PASS: TestAReceiptWhoseSendFailedAsTheJobEndedIsSentByTheRetry",
				"--- PASS: TestAFailedSendGivesBackOnlyItsOwnClaim",
				"--- PASS: TestTheAdminAndTheJobRacingSendOnce",
				"--- PASS: TestAReceiptCountsVATPerRateToTheOre",
				"--- PASS: TestAMailOutageOfAnHourDoesNotLoseTheReceipt",
				"--- PASS: TestAReceiptJobsLastFailureIsAnError",
				"--- PASS: TestTheSweepEnqueuesAReceiptWhoseJobEnded",
				"--- PASS: TestKlarnaPaysTheOrderWhenItsKlarnaOrderIsCaptured",
				"--- PASS: TestKlarnaALostPlaceAnswerIsOneOrder",
				"--- PASS: TestKlarnaFraudReviewKeepsTheOrderUntilKlarnaDecides",
				"--- PASS: TestKlarnaAnAuthorizationIsCapturedOrExpires",
				"--- PASS: TestKlarnaAnAuthorizationForACancelledOrderIsCancelled",
				"--- PASS: TestKlarnaALostSessionAnswerIsOneSession",
				"--- PASS: TestKlarnaARefusedAuthorizationLeavesTheOrderPayable",
				"--- PASS: TestKlarnaACaptureThatDoesNotMatchGoesToReview",
				"--- PASS: TestKlarnaCancelOnlyWhatKlarnaHasNotTaken",
				"--- PASS: TestKlarnaARefusedRefundCanBeTriedAgain",
				"--- PASS: TestKlarnaARefundSettledWhileAnotherCallJudgedIsNotReviewed",
				"--- PASS: TestKlarnaARefusedRefundThenARacedRetryIsRefunded",
				"--- PASS: TestKlarnaAStopAfterTheCaptureIsNotShipped",
				"--- PASS: TestKlarnaALostPlacementIsFoundBeforeAnotherToken",
				"--- PASS: TestKlarnaAPlacementThatCannotBeConfirmedGoesToReview",
				"--- PASS: TestKlarnaANotificationFindsALostPlacement",
				"--- PASS: TestKlarnaTwoTokensForOneOrderPlaceOne",
				"--- PASS: TestKlarnaTheSweepCapturesWhatThePlacementCouldNot",
				"--- PASS: TestKlarnaAnAuthorizationThatIsNotTheOrdersPaymentIsCancelled",
				"--- PASS: TestKlarnaACancelAfterALostPlacementFindsThePayment",
				"--- PASS: TestKlarnaAStopBeforeTheCaptureCancelsTheOrder",
				"--- PASS: TestKlarnaARefusedSecondSendWhileTheFirstIsUnderWayKeepsTheToken",
				"--- PASS: TestKlarnaASessionWithAnOrderAndNoTokenGoesToReview",
				"--- PASS: TestKlarnaANotificationIsTriedForADay",
				"--- PASS: TestStaffRolesComeFromTheirOwnLists",
			} {
				if !strings.Contains(string(out), want) {
					t.Errorf("%q is not in the output on %s:\n%s", want, tc.name, out)
				}
			}
		})
	}
}

func injectShopEnv(t *testing.T, before string) string {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".env", []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := injectEnv("templates/starters/shop", "demo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// injectEnv keeps the .env readable whatever shape it is in: a last line
// without a newline, an empty file, and keys written as "export KEY=",
// which godotenv reads too.
func TestInjectEnvHandlesEveryShapeOfEnvFile(t *testing.T) {
	t.Run("no trailing newline", func(t *testing.T) {
		got := injectShopEnv(t, "APP_NAME=demo")
		if !strings.HasPrefix(got, "APP_NAME=demo\n\n# Shop starter.") {
			t.Errorf("got %q", got)
		}
		env, err := godotenv.Unmarshal(got)
		if err != nil || env["APP_NAME"] != "demo" || env["SHOP_CURRENCY"] != "SEK" {
			t.Errorf("parsed %v, %v", env, err)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		got := injectShopEnv(t, "")
		if !strings.HasPrefix(got, "# Shop starter.") {
			t.Errorf("an empty .env becomes %q, want the starter's lines first", got)
		}
	})
	t.Run("export prefix", func(t *testing.T) {
		got := injectShopEnv(t, "export SHOP_CURRENCY=EUR\n")
		env, _ := godotenv.Unmarshal(got)
		if env["SHOP_CURRENCY"] != "EUR" {
			t.Errorf("export SHOP_CURRENCY=EUR became %q:\n%s", env["SHOP_CURRENCY"], got)
		}
		if strings.Count(got, "SHOP_CURRENCY=") != 1 {
			t.Errorf("SHOP_CURRENCY is written twice:\n%s", got)
		}
	})
}

// The docs an agent reads first list the templates tjo new takes; a
// template missing there is one nobody is told about.
func TestTemplateListsInTheDocsNameEveryTemplate(t *testing.T) {
	for _, file := range []string{"llms-full.txt", "skills/tjo/SKILL.md", "skills/tjo/reference/cli.md"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", file))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for i, line := range strings.Split(string(raw), "\n") {
			if !strings.Contains(line, "tjo new ") || !strings.Contains(line, "saas") {
				continue
			}
			found = true
			for name := range validTemplates {
				if !strings.Contains(line, name) {
					t.Errorf("%s:%d lists the templates without %s: %s", file, i+1, name, line)
				}
			}
		}
		if !found {
			t.Errorf("%s has no template list", file)
		}
	}
}
