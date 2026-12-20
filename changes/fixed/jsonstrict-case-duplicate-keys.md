- **Case-insensitive duplicate JSON key check**: `internal/jsonstrict`
  (`api.ReadJSON`, `api.JSONRequest`, `api.Handle`, and `validate.Bind` /
  `validate.Decode`) now rejects duplicate JSON object member names under
  Unicode simple case folding (matching `encoding/json` field resolution,
  including ASCII and special folds such as `U+212A` and `U+017F`), not only
  exact-string duplicates. Because the check runs before decoding without
  knowing the destination type, free `map[string]any` objects containing keys
  that differ only in case (such as `{"a":1,"A":2}`) now return HTTP 400 as
  well.
