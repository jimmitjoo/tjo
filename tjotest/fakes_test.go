package tjotest_test

import (
	"context"
	"fmt"
	"testing"
	"testing/fstest"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/tjotest"
)

type customer struct {
	ID    int    `db:"id,omitempty"`
	Name  string `db:"name"`
	Email string `db:"email"`
	VIP   bool   `db:"vip"`
}

var customers = tjotest.NewFactory("customers", func(n int) customer {
	return customer{Name: fmt.Sprintf("Customer %d", n), Email: fmt.Sprintf("customer%d@example.com", n)}
})

var schema = fstest.MapFS{"0001_customers.up.sql": {Data: []byte(
	`CREATE TABLE customers (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, email TEXT NOT NULL UNIQUE, vip BOOLEAN NOT NULL DEFAULT 0);`)}}

func withSchema(g *tjo.Tjo) { g.Migrations = schema }

func TestAFactoryMakesValidRowsWithOverrides(t *testing.T) {
	a, b := customers.Make(), customers.Make(func(c *customer) { c.VIP = true })
	if a.Email == b.Email {
		t.Fatalf("two made rows share an email: %q", a.Email)
	}
	if !b.VIP || a.VIP {
		t.Fatalf("override not applied: %+v %+v", a, b)
	}
}

func TestAFactoryInsertsAndSetsTheID(t *testing.T) {
	app := tjotest.New(t, withSchema)
	c := customers.Create(app, func(c *customer) { c.Name = "Ada" })
	if c.ID == 0 {
		t.Fatal("the id was not set from the insert")
	}
	var name string
	if err := app.Data.DB.Pool.QueryRow(`SELECT name FROM customers WHERE id = ?`, c.ID).Scan(&name); err != nil || name != "Ada" {
		t.Fatalf("row = %q, err = %v", name, err)
	}
	many := customers.CreateMany(app, 3)
	if len(many) != 3 || many[0].ID == many[2].ID {
		t.Fatalf("CreateMany = %+v", many)
	}
}

// Jobs shows what was enqueued, without running workers.
func TestJobsShowsWhatWasEnqueued(t *testing.T) {
	app := tjotest.New(t)
	if err := app.Background.Jobs.Enqueue(jobs.NewJob("send-receipt", "default", map[string]interface{}{"order": "42"})); err != nil {
		t.Fatal(err)
	}
	got := app.Jobs()
	if len(got) != 1 || got[0].Type != "send-receipt" || got[0].Payload["order"] != "42" {
		t.Fatalf("jobs = %+v", got)
	}
}

type orderPaid struct{ OrderID string }

// Dispatched shows every event dispatched through app.Events.
func TestDispatchedShowsEvents(t *testing.T) {
	app := tjotest.New(t)
	if err := events.Dispatch(context.Background(), app.Events, orderPaid{OrderID: "42"}); err != nil {
		t.Fatal(err)
	}
	got := tjotest.DispatchedOf[orderPaid](app)
	if len(got) != 1 || got[0].OrderID != "42" {
		t.Fatalf("dispatched = %+v", got)
	}
}
