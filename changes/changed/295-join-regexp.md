- **Faster joins in the query builder (#295):** `Join`, `LeftJoin` and `RightJoin`
  no longer compile the pattern that checks their `ON` condition
  on every call. Building a query with a join takes about a quarter of the
  time it did (19 µs down to 5 µs in `BenchmarkTjoQueryBuilderSelect`) and
  allocates 43 times instead of 372.
