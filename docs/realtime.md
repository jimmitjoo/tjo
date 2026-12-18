# Realtime across instances

`sse.Broker` and `websocket.Hub` push to the clients connected to the process
they run in. With two or more app servers behind a load balancer, a broadcast
made on one never reaches the browsers connected to another. A relay fixes
that:

```go
relay := pubsub.NewPostgres(app.Data.DB.Pool)    // LISTEN/NOTIFY, no new infrastructure
// or pubsub.NewRedis(redisPool, "myapp:")

broker := &sse.Broker{Relay: relay}
hub := websocket.NewHub(websocket.NewConfig(websocket.WithRelay(relay)))
```

With a relay every broadcast goes through it, this instance's own clients
included, so each client gets a message once whichever instance sent it. If
the relay cannot be reached, a broadcast is delivered to this instance's
clients and a warning is logged.

| Relay | Notes |
|---|---|
| `pubsub.NewMemory()` | one process; tests |
| `pubsub.NewPostgres(db)` | needs the pgx driver; a message is at most 7999 bytes (NOTIFY's limit), so send an id or a small fragment, not a page |
| `pubsub.NewRedis(pool, prefix)` | the prefix keeps applications sharing a server apart |

Delivery is at most once, to clients connected at that moment: a doorbell,
not a queue. Anything that must not be lost belongs in the job queue.
