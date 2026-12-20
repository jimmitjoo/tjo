// Package sqlarg holds values the query builder binds with a cast, for the
// framework's own packages.
package sqlarg

// BigInt is a whole number that database.QueryBuilder binds as a bigint on
// PostgreSQL (?::bigint) and as itself elsewhere.
//
// PostgreSQL types a parameter from the column it is compared with, so
// 3000000000 against an INT column is an int4 it cannot hold, and the query
// fails. Cast, it is compared across the integer types, int4 against int8:
// those operators are in the integer B-tree operator family, so an index on
// the column is still used. The parameter is cast, never the column, which
// would keep the index from being used.
type BigInt int64
