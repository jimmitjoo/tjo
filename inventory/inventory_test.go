package inventory_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/jimmitjoo/tjo/inventory"
	"github.com/jimmitjoo/tjo/jobs"
)

// ownName isolates this package's tables from other packages' tests, which
// run in parallel against the same CI databases.
const ownName = "tjo_inventory_test"

// eachDB runs fn against SQLite and every database the environment offers.
func eachDB(t *testing.T, fn func(t *testing.T, s *inventory.Store, db *sql.DB)) {
	t.Run("sqlite", func(t *testing.T) {
		// Several connections, so concurrent checkouts really compete for the
		// write lock rather than queueing behind one connection.
		db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "inv.db")+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(8)
		t.Cleanup(func() { db.Close() })
		run(t, db, jobs.DialectSQLite, fn)
	})
	if dsn := os.Getenv("TJO_TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) { run(t, open(t, "pgx", ownPostgres(t, dsn)), jobs.DialectPostgres, fn) })
	}
	for _, env := range []string{"TJO_TEST_MYSQL_DSN", "TJO_TEST_MARIADB_DSN"} {
		if dsn := os.Getenv(env); dsn != "" {
			name := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(env, "TJO_TEST_"), "_DSN"))
			t.Run(name, func(t *testing.T) {
				run(t, open(t, "mysql", ownMySQL(t, dsn)), jobs.DialectMySQL, fn)
			})
			// clientFoundRows changes what RowsAffected reports for a no-op.
			t.Run(name+"-foundrows", func(t *testing.T) {
				cfg, _ := mysqldriver.ParseDSN(ownMySQL(t, dsn))
				cfg.ClientFoundRows = true
				run(t, open(t, "mysql", cfg.FormatDSN()), jobs.DialectMySQL, fn)
			})
		}
	}
}

func open(t *testing.T, driver, dsn string) *sql.DB {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func run(t *testing.T, db *sql.DB, d jobs.Dialect, fn func(*testing.T, *inventory.Store, *sql.DB)) {
	s := inventory.New(db, d)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	fn(t, s, db)
}

func ownPostgres(t *testing.T, dsn string) string {
	admin := open(t, "pgx", dsn)
	if _, err := admin.Exec("CREATE SCHEMA IF NOT EXISTS " + ownName); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "search_path=" + ownName
}

func ownMySQL(t *testing.T, dsn string) string {
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := open(t, "mysql", dsn)
	if _, err := admin.Exec("CREATE DATABASE IF NOT EXISTS " + ownName); err != nil {
		t.Fatal(err)
	}
	cfg.DBName = ownName
	return cfg.FormatDSN()
}

// sku is unique per test, so runs never see each other's rows.
func sku(t *testing.T) string {
	return fmt.Sprintf("sku-%d", time.Now().UnixNano())
}

// The issue's bar: 50 concurrent checkouts for 10 items sell exactly 10, and
// the other 40 are told there is no stock (not a lock or busy error).
func TestFiftyCheckoutsForTenItemsSellTen(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		item := sku(t)
		if err := s.SetStock(ctx, item, 10); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		sold, refused := 0, 0
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ref := fmt.Sprintf("order-%s-%d", item, i)
				err := s.Reserve(ctx, ref, []inventory.Item{{SKU: item, Quantity: 1}}, time.Minute)
				if err == nil {
					err = s.Commit(ctx, ref)
				}
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					sold++
				case errors.Is(err, inventory.ErrInsufficientStock):
					refused++
				default:
					t.Errorf("checkout %d: %v", i, err)
				}
			}()
		}
		wg.Wait()
		if sold != 10 || refused != 40 {
			t.Fatalf("sold %d, refused %d; want 10 and 40", sold, refused)
		}
		if got, _ := s.Available(ctx, item); got != 0 {
			t.Fatalf("available after selling out = %d", got)
		}
	})
}

// Two carts with the same items in opposite order must not deadlock.
func TestMultiItemOrdersInAnyOrder(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		a, b := sku(t)+"-a", sku(t)+"-b"
		s.SetStock(ctx, a, 100)
		s.SetStock(ctx, b, 100)
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				items := []inventory.Item{{SKU: a, Quantity: 1}, {SKU: b, Quantity: 1}}
				if i%2 == 1 {
					items[0], items[1] = items[1], items[0]
				}
				if err := s.Reserve(ctx, fmt.Sprintf("cart-%s-%d", a, i), items, time.Minute); err != nil {
					t.Errorf("cart %d: %v", i, err)
				}
			}()
		}
		wg.Wait()
		for _, k := range []string{a, b} {
			if got, _ := s.Available(ctx, k); got != 80 {
				t.Errorf("%s available = %d, want 80", k, got)
			}
		}
	})
}

// All or nothing: one short item refuses the whole cart and holds nothing.
func TestAShortItemReservesNothing(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		a, b := sku(t)+"-a", sku(t)+"-b"
		s.SetStock(ctx, a, 5)
		s.SetStock(ctx, b, 1)
		err := s.Reserve(ctx, "short-"+a, []inventory.Item{{SKU: a, Quantity: 2}, {SKU: b, Quantity: 2}}, time.Minute)
		var short *inventory.ShortError
		if !errors.Is(err, inventory.ErrInsufficientStock) || !errors.As(err, &short) || short.SKU != b {
			t.Fatalf("err = %v", err)
		}
		if got, _ := s.Available(ctx, a); got != 5 {
			t.Fatalf("%s available = %d after a refused cart", a, got)
		}
		if err := s.Reserve(ctx, "unknown-"+a, []inventory.Item{{SKU: "no-such-" + a, Quantity: 1}}, time.Minute); !errors.Is(err, inventory.ErrInsufficientStock) {
			t.Fatalf("unknown SKU: %v", err)
		}
	})
}

// A retried checkout (a double click, a retry after a timeout) reserves once.
func TestReserveIsIdempotentPerReference(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		item := sku(t)
		s.SetStock(ctx, item, 10)
		for i := 0; i < 3; i++ {
			if err := s.Reserve(ctx, "retry-"+item, []inventory.Item{{SKU: item, Quantity: 4}}, time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := s.Available(ctx, item); got != 6 {
			t.Fatalf("available = %d after three identical reserves, want 6", got)
		}
		// A changed quantity reserves or gives back the difference.
		for _, c := range []struct{ qty, avail int64 }{{5, 5}, {2, 8}, {10, 0}} {
			if err := s.Reserve(ctx, "retry-"+item, []inventory.Item{{SKU: item, Quantity: c.qty}}, time.Minute); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.Available(ctx, item); got != c.avail {
				t.Fatalf("available = %d after changing to %d, want %d", got, c.qty, c.avail)
			}
		}
		if err := s.Reserve(ctx, "retry-"+item, []inventory.Item{{SKU: item, Quantity: 11}}, time.Minute); !errors.Is(err, inventory.ErrInsufficientStock) {
			t.Fatalf("raising past the stock: %v", err)
		}
	})
}

// Expiry, payment and cancellation race; the reservation row decides, and
// a payment that arrives after the stock went back is told so.
func TestCommitReleaseAndExpiry(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		s.SetClock(func() time.Time { return now })
		item := sku(t)
		s.SetStock(ctx, item, 3)

		s.Reserve(ctx, "paid-"+item, []inventory.Item{{SKU: item, Quantity: 1}}, 10*time.Minute)
		s.Reserve(ctx, "late-"+item, []inventory.Item{{SKU: item, Quantity: 1}}, 10*time.Minute)
		s.Reserve(ctx, "gone-"+item, []inventory.Item{{SKU: item, Quantity: 1}}, 10*time.Minute)

		// Paid during downtime, after expires_at, before any sweep: it stands.
		now = now.Add(15 * time.Minute)
		if err := s.Commit(ctx, "paid-"+item); err != nil {
			t.Fatalf("commit of an expired but unswept reservation: %v", err)
		}
		if err := s.Release(ctx, "gone-"+item); err != nil {
			t.Fatal(err)
		}
		n, err := s.ReleaseExpired(ctx)
		if err != nil || n != 1 {
			t.Fatalf("ReleaseExpired = %d, %v; want only late-", n, err)
		}
		if got, _ := s.Available(ctx, item); got != 2 {
			t.Fatalf("available = %d, want 2 (one sold, two back)", got)
		}

		if err := s.Commit(ctx, "late-"+item); !errors.Is(err, inventory.ErrReservationReleased) {
			t.Fatalf("payment after expiry: %v", err)
		}
		if err := s.Commit(ctx, "paid-"+item); err != nil {
			t.Fatalf("second commit: %v", err) // a redelivered webhook
		}
		if err := s.Release(ctx, "paid-"+item); err == nil {
			t.Fatal("released a sold reservation")
		}
		if err := s.Commit(ctx, "never-"+item); !errors.Is(err, inventory.ErrNoReservation) {
			t.Fatalf("unknown reference: %v", err)
		}
		// A released cart can check out again.
		if err := s.Reserve(ctx, "late-"+item, []inventory.Item{{SKU: item, Quantity: 1}}, 10*time.Minute); err != nil {
			t.Fatalf("re-reserve after expiry: %v", err)
		}
		if got, _ := s.Available(ctx, item); got != 1 {
			t.Fatalf("available = %d, want 1", got)
		}
	})
}

// The reservation joins the caller's transaction: a rolled-back order holds
// no stock.
func TestReserveInTheOrdersTransaction(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, db *sql.DB) {
		ctx := context.Background()
		item := sku(t)
		s.SetStock(ctx, item, 2)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ReserveTx(ctx, tx, "tx-"+item, []inventory.Item{{SKU: item, Quantity: 2}}, time.Minute); err != nil {
			t.Fatal(err)
		}
		tx.Rollback()
		if got, _ := s.Available(ctx, item); got != 2 {
			t.Fatalf("available = %d after rollback", got)
		}
	})
}

// Found in review of #225.
func TestReviewEdgeCases(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		a, b := sku(t)+"-a", sku(t)+"-b"
		s.SetStock(ctx, a, 10)
		s.SetStock(ctx, b, 10)

		// One SKU listed twice with huge quantities must not wrap into 1.
		if err := s.Reserve(ctx, "wrap-"+a, []inventory.Item{{SKU: a, Quantity: math.MaxInt64}, {SKU: a, Quantity: math.MaxInt64}, {SKU: a, Quantity: 3}}, time.Minute); err == nil {
			t.Error("an overflowing quantity was reserved")
		}

		// A reference whose first cart was released and second sold is sold:
		// releasing it must not report success.
		ref := "mixed-" + a
		s.Reserve(ctx, ref, []inventory.Item{{SKU: a, Quantity: 1}, {SKU: b, Quantity: 1}}, time.Minute)
		s.Release(ctx, ref)
		s.Reserve(ctx, ref, []inventory.Item{{SKU: a, Quantity: 1}}, time.Minute)
		if err := s.Commit(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if err := s.Release(ctx, ref); !errors.Is(err, inventory.ErrAlreadyCommitted) {
			t.Errorf("release of a partly sold reference: %v", err)
		}

		// SKUs and references are case-sensitive on every database.
		upper := strings.ToUpper(a)
		if err := s.SetStock(ctx, upper, 4); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Available(ctx, a); got != 9 {
			t.Errorf("%s available = %d after stocking %s", a, got, upper)
		}
		if err := s.Reserve(ctx, strings.ToUpper(ref), []inventory.Item{{SKU: upper, Quantity: 1}}, time.Minute); err != nil {
			t.Errorf("a reference differing only in case: %v", err)
		}
	})
}

// From the second review of #225: a customer back at checkout with one more
// item must not leave the first items to expire while the order is paid for.
func TestReservingAgainRenewsTheWholeCart(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		s.SetClock(func() time.Time { return now })
		a, b, c := sku(t)+"-a", sku(t)+"-b", sku(t)+"-c"
		for _, k := range []string{a, b, c} {
			s.SetStock(ctx, k, 1)
		}
		ref := "renew-" + a
		if err := s.Reserve(ctx, ref, []inventory.Item{{SKU: a, Quantity: 1}, {SKU: b, Quantity: 1}}, time.Minute); err != nil {
			t.Fatal(err)
		}
		now = now.Add(50 * time.Second)
		if err := s.Reserve(ctx, ref, []inventory.Item{{SKU: a, Quantity: 1}, {SKU: b, Quantity: 1}, {SKU: c, Quantity: 1}}, 15*time.Minute); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Minute)
		if n, err := s.ReleaseExpired(ctx); err != nil || n != 0 {
			t.Fatalf("swept %d, %v: the renewed cart expired", n, err)
		}
		if err := s.Reserve(ctx, "other-"+a, []inventory.Item{{SKU: a, Quantity: 1}}, time.Minute); !errors.Is(err, inventory.ErrInsufficientStock) {
			t.Fatalf("someone else got a held item: %v", err)
		}
		if err := s.Commit(ctx, ref); err != nil {
			t.Fatal(err)
		}
	})
}

// A cart that loses an item gives its stock back; a cart part of which went
// back is not committed as a whole.
func TestShrinkingCartAndPartialRelease(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		a, b := sku(t)+"-a", sku(t)+"-b"
		s.SetStock(ctx, a, 1)
		s.SetStock(ctx, b, 1)
		ref := "shrink-" + a
		s.Reserve(ctx, ref, []inventory.Item{{SKU: a, Quantity: 1}, {SKU: b, Quantity: 1}}, time.Minute)
		if err := s.Reserve(ctx, ref, []inventory.Item{{SKU: a, Quantity: 1}}, time.Minute); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Available(ctx, b); got != 1 {
			t.Fatalf("%s available = %d after leaving the cart", b, got)
		}
		if err := s.Commit(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Available(ctx, a); got != 0 {
			t.Fatalf("%s available = %d after selling it", a, got)
		}
	})
}

// A cart larger than the sweep's batch is reserved and sold whole.
func TestLargeCartIsCommittedWhole(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		base := sku(t)
		items := make([]inventory.Item, 1005)
		for i := range items {
			items[i] = inventory.Item{SKU: fmt.Sprintf("%s-%04d", base, i), Quantity: 1}
			s.SetStock(ctx, items[i].SKU, 1)
		}
		ref := "large-" + base
		for i := 0; i < 2; i++ {
			if err := s.Reserve(ctx, ref, items, time.Minute); err != nil {
				t.Fatalf("reserve %d: %v", i, err)
			}
		}
		if err := s.Commit(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Available(ctx, items[1004].SKU); got != 0 {
			t.Fatalf("the last item is still available (%d): the cart was sold in part", got)
		}
	})
}

// OnHand is the count an admin edits; Available is what can be sold. A
// stock form pre-filled with Available and saved unchanged would set on hand
// to it and lose the reserved quantity (#177).
func TestOnHandCountsReservedStock(t *testing.T) {
	eachDB(t, func(t *testing.T, s *inventory.Store, _ *sql.DB) {
		ctx := context.Background()
		item := sku(t)
		if n, err := s.OnHand(ctx, item); err != nil || n != 0 {
			t.Fatalf("OnHand of an unknown SKU = %d, %v; want 0", n, err)
		}
		if err := s.SetStock(ctx, item, 10); err != nil {
			t.Fatal(err)
		}
		ref := "order-" + item
		if err := s.Reserve(ctx, ref, []inventory.Item{{SKU: item, Quantity: 4}}, time.Hour); err != nil {
			t.Fatal(err)
		}
		if n, err := s.OnHand(ctx, item); err != nil || n != 10 {
			t.Errorf("OnHand with 4 reserved = %d, %v; want 10", n, err)
		}
		if n, err := s.Available(ctx, item); err != nil || n != 6 {
			t.Errorf("Available with 4 reserved = %d, %v; want 6", n, err)
		}
		if err := s.Commit(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if n, err := s.OnHand(ctx, item); err != nil || n != 6 {
			t.Errorf("OnHand after selling 4 = %d, %v; want 6", n, err)
		}
	})
}
