# Testing an application

`tjotest.New(t)` builds the real application inside a test: its router and
middleware, a fresh SQLite database in a temporary directory, the in-memory
session store, and fakes for mail and SMS. Requests go through the router the
way production sends them.

```go
func TestCheckout(t *testing.T) {
	app := tjotest.New(t, func(g *tjo.Tjo) { g.Migrations = migrations })
	app.Router().Post("/checkout", h.Checkout)

	customer := factories.Customers.Create(app)
	res := app.Post("/checkout", url.Values{"customer_id": {strconv.Itoa(customer.ID)}})

	// what happened, without running workers or sending anything
	mails := app.Mails()                                  // sent mail, rendered
	texts := app.Texts()                                  // sent SMS
	jobs := app.Jobs()                                    // enqueued jobs
	paid := tjotest.DispatchedOf[events.OrderPaid](app)   // dispatched events
}
```

Each `tjotest.New` has its own database, so tests do not see each other's
rows, and its configuration is passed to it as a value rather than set in the
process environment, so tests can call `t.Parallel()`. A test that sets
variables of its own with `t.Setenv` cannot, by Go's rules for `t.Setenv`.

## Factories

A factory builds a valid row and, with `Create`, inserts it:

```go
// factories/customer.go (tjo make factory Customer)
var Customers = tjotest.NewFactory("customers", func(n int) data.Customer {
	return data.Customer{Name: fmt.Sprintf("Customer %d", n), Email: fmt.Sprintf("customer%d@example.com", n)}
})
```

```go
c := factories.Customers.Make()                                   // not inserted
c = factories.Customers.Create(app, func(c *data.Customer) { c.VIP = true })
all := factories.Customers.CreateMany(app, 10)
```

`n` counts up for each factory, so unique columns stay unique. Fields are
written by their `db` tags, as `database.Values` reads them; an `id` tagged
`omitempty` is left to the database and set on the returned value. The
`factories` package is only imported from tests, so it is not compiled into
the application.

## Time

The application's clock is the test's to move. A reset token valid for an
hour, a cache entry with a minute to live and a delayed job are all judged by
it:

```go
app.Travel(2 * time.Hour)                          // forward
app.Freeze(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) // stop at an instant
now := app.Now()
```

Request contexts carry it (`clock.Now(r.Context())`), and the SQL cache and
the job queue read it. Code of your own that decides whether something has
expired should ask `clock.Now(ctx)` rather than `time.Now()`. Redis and Badger
expire entries themselves, so only the database cache follows the clock.

## Outbound HTTP

Give the code under test a client from `httpclient.New(httpclient.WithTransport(fake))`
with `fake := httpclient.NewFake()`; see http-client.md.

## Notifications

Mail and SMS notifications land in `app.Mails()` and `app.Texts()`; the
database channel is read with `Notifier.Unread`.
