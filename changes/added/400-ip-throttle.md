- **The IP throttle can share its budget across instances (#400):** with
  `security.ThrottleConfig.Counter` set (a `cache.RedisCache` or
  `cache.SQLCache`), each address's `RequestsPerMinute` is counted on that
  shared backend in windows aligned to the clock, so N instances behind a
  load balancer no longer give an address N times its budget. Penalties,
  suspicious-behaviour detection, subnet limits and the lists stay in each
  instance. A backend outage answers 503 unless `CounterFailOpen` is set.
