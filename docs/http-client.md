# HTTP client

`httpclient.New` returns a plain `*http.Client` for calling other services:
payment providers, shipping, an ERP, a search engine. Anything that accepts an
`*http.Client` accepts it.

```go
client := httpclient.New()
res, err := client.Get("https://api.example.com/orders/42")
```

What it adds to `http.Client`:

- **A timeout.** 30 seconds for the whole request, retries included.
  `http.DefaultClient` has none, so a service that never answers holds the
  goroutine forever. `httpclient.WithTimeout` changes it.
- **Retries where they are safe.** Network errors and 429, 502, 503 and 504
  answers are retried for GET, HEAD, OPTIONS, PUT and DELETE, and for any
  request with an `Idempotency-Key` header. A POST without one is sent once:
  retrying "capture payment" after a timeout can capture it twice. 2 retries
  by default (`WithRetries`), waiting 200 ms and doubling to 5 s with jitter
  (`WithBackoff`), or what `Retry-After` says, capped at the maximum. When the
  retries run out, the last answer is returned as it is; a cancelled context
  stops waiting.
- **A request log without credentials.** At debug level, each attempt is
  logged with method, URL, attempt, duration and status. `Authorization`,
  `Cookie` and API-key headers, query parameter values and URL user info are
  redacted. `WithLogger` sets the logger.

## Tracing

Wrap the transport the client sends through:

```go
client := httpclient.New(httpclient.WithTransport(otelhttp.NewTransport(http.DefaultTransport)))
```

## In tests

```go
fake := httpclient.NewFake()
fake.On("POST", "https://api.stripe.com/v1/refunds").Respond(200, `{"id":"re_1"}`)
client := httpclient.New(httpclient.WithTransport(fake))

// ... code under test uses client ...

reqs := fake.Requests()   // method, URL, headers and body of each request
```

A request no route matches is an error (`httpclient.ErrUnexpected`), never an
empty 200, so a test cannot pass by calling the wrong URL.
