// Package pubsub carries messages between the instances of an application,
// so a broadcast made on one server reaches the clients connected to another
// (sse.Broker and websocket.Hub take one as their Relay).
//
// Backends: NewMemory for a single instance and tests, NewPostgres
// (LISTEN/NOTIFY, no extra infrastructure when Postgres is the database) and
// NewRedis. Delivery is at most once and only to subscribers connected at the
// time: it is a doorbell for live clients, not a queue. Use the job queue for
// anything that must not be lost.
package pubsub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gomodule/redigo/redis"
	"github.com/jackc/pgx/v5/stdlib"
)

// PubSub publishes to and subscribes on named channels.
type PubSub interface {
	Publish(ctx context.Context, channel string, payload []byte) error
	// Subscribe calls fn for every message on channel until ctx is done.
	Subscribe(ctx context.Context, channel string, fn func(payload []byte)) error
}

// Memory delivers within one process.
type Memory struct {
	mu   sync.RWMutex
	next int
	subs map[string]map[int]func([]byte)
}

// NewMemory returns an in-process PubSub.
func NewMemory() *Memory { return &Memory{subs: map[string]map[int]func([]byte){}} }

func (m *Memory) Publish(ctx context.Context, channel string, payload []byte) error {
	m.mu.RLock()
	subs := make([]func([]byte), 0, len(m.subs[channel]))
	for _, fn := range m.subs[channel] {
		subs = append(subs, fn)
	}
	m.mu.RUnlock()
	for _, fn := range subs {
		fn(append([]byte(nil), payload...))
	}
	return nil
}

func (m *Memory) Subscribe(ctx context.Context, channel string, fn func([]byte)) error {
	m.mu.Lock()
	m.next++
	id := m.next
	if m.subs[channel] == nil {
		m.subs[channel] = map[int]func([]byte){}
	}
	m.subs[channel][id] = fn
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		m.mu.Lock()
		delete(m.subs[channel], id)
		m.mu.Unlock()
	}()
	return nil
}

// Postgres uses LISTEN/NOTIFY on the application's database. A payload is
// limited to 8000 bytes by Postgres; Publish refuses a larger one rather than
// letting the server reject it later.
type Postgres struct{ db *sql.DB }

// NewPostgres returns a PubSub over db, which must use the pgx stdlib driver.
func NewPostgres(db *sql.DB) *Postgres { return &Postgres{db: db} }

// MaxPostgresPayload is NOTIFY's limit.
const MaxPostgresPayload = 7999

func (p *Postgres) Publish(ctx context.Context, channel string, payload []byte) error {
	if len(payload) > MaxPostgresPayload {
		return fmt.Errorf("pubsub: %d bytes is over the %d bytes Postgres NOTIFY carries", len(payload), MaxPostgresPayload)
	}
	_, err := p.db.ExecContext(ctx, `SELECT pg_notify($1, $2)`, channel, string(payload))
	return err
}

// Subscribe holds one connection from the pool for LISTEN until ctx is done,
// reconnecting after a dropped connection.
func (p *Postgres) Subscribe(ctx context.Context, channel string, fn func([]byte)) error {
	ready := make(chan error, 1)
	go func() {
		first := true
		for ctx.Err() == nil {
			err := p.listen(ctx, channel, fn, func() {
				if first {
					first = false
					ready <- nil
				}
			})
			if first {
				first = false
				ready <- err
				return
			}
			if ctx.Err() == nil {
				slog.Warn("pubsub: postgres listener stopped, reconnecting", "channel", channel, "error", err)
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
			}
		}
	}()
	return <-ready
}

func (p *Postgres) listen(ctx context.Context, channel string, fn func([]byte), listening func()) error {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errors.New("pubsub: NewPostgres needs the pgx stdlib driver")
		}
		pg := c.Conn()
		ident := `"` + strings.ReplaceAll(channel, `"`, `""`) + `"`
		if _, err := pg.Exec(ctx, "LISTEN "+ident); err != nil {
			return err
		}
		listening()
		defer func() {
			unlisten, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			pg.Exec(unlisten, "UNLISTEN "+ident)
		}()
		for {
			n, err := pg.WaitForNotification(ctx)
			if err != nil {
				return err
			}
			fn([]byte(n.Payload))
		}
	})
}

// Redis uses PUBLISH/SUBSCRIBE. prefix keeps applications sharing a server
// apart.
type Redis struct {
	pool   *redis.Pool
	prefix string
}

// NewRedis returns a PubSub over pool.
func NewRedis(pool *redis.Pool, prefix string) *Redis { return &Redis{pool: pool, prefix: prefix} }

func (r *Redis) Publish(ctx context.Context, channel string, payload []byte) error {
	conn, err := r.pool.GetContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Do("PUBLISH", r.prefix+channel, payload)
	return err
}

func (r *Redis) Subscribe(ctx context.Context, channel string, fn func([]byte)) error {
	// The first subscription is made here so a bad address is reported to
	// the caller; after that the reader reconnects on its own.
	conn, err := r.subscribe(ctx, channel)
	if err != nil {
		return err
	}
	go func() {
		for {
			r.read(ctx, conn, fn)
			if ctx.Err() != nil {
				return
			}
			slog.Warn("pubsub: redis subscription dropped, reconnecting", "channel", channel)
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				if conn, err = r.subscribe(ctx, channel); err == nil {
					break
				}
			}
		}
	}()
	return nil
}

// subscribe opens a connection of its own, not one from the pool: a pooled
// connection may not be closed while another goroutine reads from it, and a
// raw one may, which is how the reader is stopped.
func (r *Redis) subscribe(ctx context.Context, channel string) (redis.PubSubConn, error) {
	var conn redis.Conn
	var err error
	switch {
	case r.pool.DialContext != nil:
		conn, err = r.pool.DialContext(ctx)
	case r.pool.Dial != nil:
		conn, err = r.pool.Dial()
	default:
		return redis.PubSubConn{}, errors.New("pubsub: the redis pool has no Dial function")
	}
	if err != nil {
		return redis.PubSubConn{}, err
	}
	psc := redis.PubSubConn{Conn: conn}
	if err := psc.Subscribe(r.prefix + channel); err != nil {
		conn.Close()
		return redis.PubSubConn{}, err
	}
	for { // live once Redis confirms
		switch v := psc.Receive().(type) {
		case redis.Subscription:
			return psc, nil
		case error:
			conn.Close()
			return redis.PubSubConn{}, v
		}
	}
}

// read delivers messages until the connection ends or ctx is done.
func (r *Redis) read(ctx context.Context, psc redis.PubSubConn, fn func([]byte)) {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
		case <-stop:
		}
		psc.Conn.Close()
	}()
	for {
		switch v := psc.Receive().(type) {
		case redis.Message:
			fn(v.Data)
		case error:
			return
		}
	}
}
