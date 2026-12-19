package pubsub_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gomodule/redigo/redis"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/pubsub"
)

// Two instances of an application share a backend: what one publishes, the
// other receives, and so does the publisher itself.
func conformance(t *testing.T, a, b pubsub.PubSub) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotA, gotB := make(chan string, 4), make(chan string, 4)
	if err := a.Subscribe(ctx, "orders", func(p []byte) { gotA <- string(p) }); err != nil {
		t.Fatal(err)
	}
	if err := b.Subscribe(ctx, "orders", func(p []byte) { gotB <- string(p) }); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // subscriptions are live before publishing

	if err := a.Publish(ctx, "orders", []byte(`{"id":42}`)); err != nil {
		t.Fatal(err)
	}
	for name, ch := range map[string]chan string{"publisher": gotA, "other instance": gotB} {
		select {
		case got := <-ch:
			if got != `{"id":42}` {
				t.Fatalf("%s got %q", name, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s received nothing", name)
		}
	}

	// A message on another channel is not delivered here.
	_ = a.Publish(ctx, "invoices", []byte("x"))
	select {
	case got := <-gotB:
		t.Fatalf("received %q from another channel", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestMemory(t *testing.T) {
	m := pubsub.NewMemory()
	conformance(t, m, m)
}

func TestRedis(t *testing.T) {
	srv := miniredis.RunT(t)
	pool := func() *redis.Pool {
		return &redis.Pool{Dial: func() (redis.Conn, error) { return redis.Dial("tcp", srv.Addr()) }}
	}
	conformance(t, pubsub.NewRedis(pool(), "app:"), pubsub.NewRedis(pool(), "app:"))
}

func TestPostgres(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	// Two instances on one database of the test's own: a NOTIFY reaches
	// every listener in its database, so on the server's default one a
	// fixed "orders" heard another run's messages (#255).
	dsn = testdb.Postgres(t, dsn)
	open := func() *sql.DB {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	conformance(t, pubsub.NewPostgres(open()), pubsub.NewPostgres(open()))
}

func TestPostgresRefusesAPayloadOverTheNotifyLimit(t *testing.T) {
	dsn := os.Getenv("TJO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TJO_TEST_POSTGRES_DSN is not set")
	}
	db := testdb.Open(t, "pgx", dsn)
	big := make([]byte, 9000)
	if err := pubsub.NewPostgres(db).Publish(context.Background(), "orders", big); err == nil {
		t.Fatal("a payload over NOTIFY's 8000 bytes was accepted")
	}
}

// A Redis restart drops the subscription; the subscriber reconnects and
// receives again.
func TestRedisReconnects(t *testing.T) {
	srv := miniredis.RunT(t)
	addr := srv.Addr()
	pool := &redis.Pool{Dial: func() (redis.Conn, error) { return redis.Dial("tcp", addr) }}
	ps := pubsub.NewRedis(pool, "app:")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan string, 4)
	if err := ps.Subscribe(ctx, "orders", func(p []byte) { got <- string(p) }); err != nil {
		t.Fatal(err)
	}

	srv.Close()
	if err := srv.StartAddr(addr); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_ = ps.Publish(ctx, "orders", []byte("after restart"))
		select {
		case m := <-got:
			if m == "after restart" {
				return
			}
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Fatal("no message after Redis restarted")
}
