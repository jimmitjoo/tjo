package tjotest

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"

	"github.com/jimmitjoo/tjo/database"
)

// Job is one job the application enqueued, as the queue holds it.
type Job struct {
	ID      string
	Type    string
	Queue   string
	Status  string
	Payload map[string]any
}

// Jobs returns the jobs in the application's queue, oldest first, so a test
// can assert what was enqueued without running workers.
func (a *App) Jobs() []Job {
	a.t.Helper()
	rows, err := a.Data.DB.Pool.Query(`SELECT id, type, queue, status, payload FROM tjo_jobs ORDER BY created_at, id`)
	if err != nil {
		a.t.Fatalf("tjotest: reading jobs: %v", err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		var payload string
		if err := rows.Scan(&j.ID, &j.Type, &j.Queue, &j.Status, &payload); err != nil {
			a.t.Fatalf("tjotest: reading jobs: %v", err)
		}
		if err := json.Unmarshal([]byte(payload), &j.Payload); err != nil {
			a.t.Fatalf("tjotest: job %s payload: %v", j.ID, err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		a.t.Fatalf("tjotest: reading jobs: %v", err)
	}
	return out
}

// Dispatched returns every event dispatched through app.Events, in order.
func (a *App) Dispatched() []any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]any(nil), a.dispatched...)
}

// DispatchedOf returns the dispatched events of type E, in order.
func DispatchedOf[E any](a *App) []E {
	var out []E
	for _, e := range a.Dispatched() {
		if v, ok := e.(E); ok {
			out = append(out, v)
		}
	}
	return out
}

// Factory builds valid rows of T for tests:
//
//	var Customers = tjotest.NewFactory("customers", func(n int) data.Customer {
//	    return data.Customer{Name: fmt.Sprintf("Customer %d", n), Email: fmt.Sprintf("c%d@example.com", n)}
//	})
//
//	c := Customers.Create(app, func(c *data.Customer) { c.VIP = true })
//
// n counts up per factory, so unique columns stay unique across a test.
type Factory[T any] struct {
	table string
	build func(n int) T
	seq   atomic.Int64
}

// NewFactory returns a Factory inserting into table, building each row with
// build. T's fields are written by their db tags, as database.Values reads
// them; an id tagged omitempty is left to the database and set on the result.
func NewFactory[T any](table string, build func(n int) T) *Factory[T] {
	return &Factory[T]{table: table, build: build}
}

// Make builds a row without inserting it.
func (f *Factory[T]) Make(overrides ...func(*T)) T {
	v := f.build(int(f.seq.Add(1)))
	for _, o := range overrides {
		o(&v)
	}
	return v
}

// Create builds a row, inserts it into the application's database and returns
// it with its id. A failed insert fails the test.
func (f *Factory[T]) Create(a *App, overrides ...func(*T)) T {
	a.t.Helper()
	v := f.Make(overrides...)
	id, err := database.NewQueryBuilder(a.Data.DB.Pool).Table(f.table).
		InsertGetID(context.Background(), database.Values(v))
	if err != nil {
		a.t.Fatalf("tjotest: factory for %s: %v", f.table, err)
	}
	setID(&v, id)
	return v
}

// CreateMany creates n rows.
func (f *Factory[T]) CreateMany(a *App, n int, overrides ...func(*T)) []T {
	a.t.Helper()
	out := make([]T, n)
	for i := range out {
		out[i] = f.Create(a, overrides...)
	}
	return out
}

// setID sets the field tagged db:"id" (with or without options), if T has an
// integer one.
func setID(ptr any, id int64) {
	v := reflect.ValueOf(ptr).Elem()
	if v.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < v.NumField(); i++ {
		tag := v.Type().Field(i).Tag.Get("db")
		if tag != "id" && (len(tag) < 3 || tag[:3] != "id,") {
			continue
		}
		switch f := v.Field(i); f.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			f.SetInt(id)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			f.SetUint(uint64(id))
		}
		return
	}
}
