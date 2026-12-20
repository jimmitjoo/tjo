- **A UNION with parameters on both sides works on PostgreSQL (#171):** the
  UNION side's placeholders started again at `$1`. They are now numbered once
  across the whole statement. `Count` no longer changes the builder's select
  list.
