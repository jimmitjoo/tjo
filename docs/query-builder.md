# Query Builder

Tjo includes a fluent, SQL-injection-safe query builder for building database queries without writing raw SQL.

There is one way to read and write rows: build the query with `QueryBuilder`,
then run it with `database.All` or `database.One` (reads) or `Insert`,
`Update` and `Delete` (writes). Every method that reaches the database takes a
`context.Context` first, so a request that is cancelled or times out stops its
query too. The models `tjo make model` generates are written the same way.


## Database dialects

The builder emits `?` placeholders, which MySQL, MariaDB and SQLite accept.
PostgreSQL does not: its wire protocol takes `$1, $2, ...` only, and a `?`
comes back as a syntax error.

Tell the builder which one you are on:

```go
qb := database.NewQueryBuilder(db).WithDialect(database.DialectDollar)

// or derive it from your DATABASE_TYPE
qb := database.NewQueryBuilder(db).WithDialect(database.DialectFor(cfg.Database.Type))
```

Generated applications do this once, in `data.NewDB`, from the framework's
resolved `DATABASE_TYPE`; every model queries through that.

The default is `DialectQuestion`, so MySQL and SQLite users need no change.

`Raw` and `RawExec` are passed through untouched: write those in your own
database's placeholder syntax.

## Quick Start

```go
import "github.com/jimmitjoo/tjo/database"

type User struct {
    ID    int    `db:"id,omitempty"`
    Name  string `db:"name"`
    Email string `db:"email"`
}

// ctx is the request's context: r.Context() in a handler.
users, err := database.All[User](ctx, database.NewQueryBuilder(db).
    Table("users").
    Where("active", "=", true).
    OrderBy("created_at", "DESC"))
```

A builder collects one query and is then spent: start a new one with
`NewQueryBuilder` (or your application's `data.DB.Table`) for each query.

---

## Reading Rows

### All rows

```go
users, err := database.All[User](ctx, qb.Table("users"))
// SELECT * FROM users
```

`All` returns an empty slice, not nil, when nothing matches.

### One row

```go
user, err := database.One[User](ctx, qb.Table("users").Where("id", "=", 1))
// SELECT * FROM users WHERE id = ? LIMIT 1
if errors.Is(err, sql.ErrNoRows) {
    // not found
}
```

### How rows map to structs

- A column goes into the field whose `db` tag names it. Options after a comma
  (`db:"id,omitempty"`) are allowed, `db:"-"` and untagged fields are skipped,
  and fields promoted from embedded structs count.
- A column with no field is ignored, so `SELECT *` keeps working after a
  migration adds a column.
- `NULL` becomes the field's zero value. Use a pointer or a `sql.Null*` field
  where `NULL` and zero must differ.
- `T` may be a struct or a pointer to one (`All[*User]`), or a single-column
  value such as `string` or `int64` when you `Select` one column:

```go
emails, err := database.All[string](ctx, qb.Table("users").Select("email"))
```

### Select specific columns

```go
users, err := database.All[User](ctx, qb.Table("users").Select("id", "name", "email"))
// SELECT id, name, email FROM users
```

### Unscanned rows

`Get` returns the `*sql.Rows` for the cases where the columns are not known
ahead of time (the admin panel is one). Close them.

```go
rows, err := qb.Table("users").Get(ctx)
```

---

## Where Conditions

### Basic Where

```go
qb.Table("users").Where("status", "=", "active")
// SELECT * FROM users WHERE status = ?
```

### Multiple Conditions (AND)

```go
qb.Table("users").
    Where("status", "=", "active").
    Where("role", "=", "admin")
// SELECT * FROM users WHERE status = ? AND role = ?
```

### Or Conditions

```go
qb.Table("users").
    Where("role", "=", "admin").
    OrWhere("role", "=", "moderator")
// SELECT * FROM users WHERE role = ? OR role = ?
```

The conditions are one flat chain with no parentheses, so SQL's precedence
applies: `Where(a).Where(b).OrWhere(c)` is `a AND b OR c`, which reads as
`(a AND b) OR c`. A filter that must hold for every row is therefore not a
`Where`; use `Require`.

### Required Conditions (scoping)

`Require` adds a condition no other condition can escape. The required
conditions are rendered first, ANDed, and everything from `Where`, `OrWhere`,
`WhereIn` and the rest goes after them in parentheses:

```go
qb.Table("invoices").
    Require("organization_id", "=", orgID).
    Where("status", "=", "draft").
    OrWhere("status", "=", "unpaid")
// SELECT * FROM invoices WHERE organization_id = ? AND (status = ? OR status = ?)
```

With `Where` in its place the same chain is
`organization_id = ? AND status = ? OR status = ?`, and every organization's
unpaid invoices come back.

It holds for every statement that has a WHERE: `Get`, `All`, `One`, `Count`,
`Exists`, `Paginate`, `Chunk` and `ChunkByID`, and `Update`, `Delete`,
`SoftDelete` and `Restore`. Where in the chain it is called does not matter,
several are all ANDed, and a builder without one renders its WHERE exactly as
before. The value is always bound, so `Require` takes the comparison operators
(`=`, `!=`, `<`, `LIKE`, ...) and refuses `IN`, `BETWEEN` and `IS NULL`.

`auth.ScopeTo` is the tenancy helper built on it, and the way to scope a query
to the active organization:

```go
qb, err := auth.ScopeTo(ctx, database.NewQueryBuilder(db).Table("invoices"), "organization_id")
if err != nil {
    return err // no active organization: an error, never an unscoped query
}
invoices, err := database.All[Invoice](ctx, qb.Where("status", "=", "draft").OrWhere("status", "=", "unpaid"))
// ... WHERE organization_id = ? AND (status = ? OR status = ?)
```

### Supported Operators

| Operator | Description |
|----------|-------------|
| `=` | Equal |
| `!=`, `<>` | Not equal |
| `<`, `>` | Less than, greater than |
| `<=`, `>=` | Less than or equal, greater than or equal |
| `LIKE` | Pattern matching |
| `NOT LIKE` | Negative pattern matching |
| `IN` | In a list of values: a slice or an array |
| `NOT IN` | Not in a list of values: a slice or an array |
| `BETWEEN` | Between two values: a slice or an array of two |
| `IS NULL` | Is null |
| `IS NOT NULL` | Is not null |
| `REGEXP` | Regular expression (MySQL) |

Every value is a bound parameter. With `IN`, `NOT IN` and `BETWEEN` it is a list of them, a slice or an array, so `Where` takes the same values as `WhereIn` and `WhereBetween`. Any other value with those operators is an error, before any SQL runs.

### Where In

```go
qb.Table("users").WhereIn("id", []interface{}{1, 2, 3})
// SELECT * FROM users WHERE id IN (?, ?, ?)
qb.Table("users").Where("id", "IN", []int{1, 2, 3})
// the same
```

### Where Between

```go
qb.Table("users").WhereBetween("age", 18, 65)
// SELECT * FROM users WHERE age BETWEEN ? AND ?
qb.Table("users").Where("age", "BETWEEN", []int{18, 65})
// the same
```

### Where Null / Not Null

```go
// Find users without email
qb.Table("users").WhereNull("email")
// SELECT * FROM users WHERE email IS NULL

// Find users with email
qb.Table("users").WhereNotNull("email")
// SELECT * FROM users WHERE email IS NOT NULL
```

### LIKE Queries

```go
qb.Table("users").Where("name", "LIKE", "John%")
// SELECT * FROM users WHERE name LIKE ?
```

---

## Joins

### Inner Join

```go
qb.Table("users").
    Join("profiles", "users.id = profiles.user_id")
// SELECT * FROM users INNER JOIN profiles ON users.id = profiles.user_id
```

### Left Join

```go
qb.Table("users").
    LeftJoin("orders", "users.id = orders.user_id")
// SELECT * FROM users LEFT JOIN orders ON users.id = orders.user_id
```

### Right Join

```go
qb.Table("posts").
    RightJoin("users", "posts.author_id = users.id")
// SELECT * FROM posts RIGHT JOIN users ON posts.author_id = users.id
```

### Multiple Joins

```go
qb.Table("users").
    Join("profiles", "users.id = profiles.user_id").
    LeftJoin("orders", "users.id = orders.user_id").
    Select("users.name", "profiles.bio", "orders.total")
// SELECT users.name, profiles.bio, orders.total FROM users
// INNER JOIN profiles ON users.id = profiles.user_id
// LEFT JOIN orders ON users.id = orders.user_id
```

---

## Ordering and Grouping

### Order By

```go
// Ascending (default)
qb.Table("users").OrderBy("name", "ASC")
// SELECT * FROM users ORDER BY name ASC

// Descending
qb.Table("users").OrderBy("created_at", "DESC")
// SELECT * FROM users ORDER BY created_at DESC

// Multiple columns
qb.Table("users").
    OrderBy("status", "ASC").
    OrderBy("name", "DESC")
// SELECT * FROM users ORDER BY status ASC, name DESC
```

### Group By

```go
qb.Table("orders").
    Select("user_id", "COUNT(*) AS order_count").
    GroupBy("user_id")
// SELECT user_id, COUNT(*) AS order_count FROM orders GROUP BY user_id
```

### Having

```go
qb.Table("orders").
    Select("user_id", "SUM(total) AS total_spent").
    GroupBy("user_id").
    Having("SUM(total)", ">", 1000)
// SELECT user_id, SUM(total) AS total_spent FROM orders
// GROUP BY user_id HAVING SUM(total) > ?
```

---

## Pagination

### Limit and Offset

```go
qb.Table("users").Limit(10).Offset(20)
// SELECT * FROM users LIMIT 10 OFFSET 20
```

### Paginate Helper

```go
// Get page 3 with 15 items per page
qb.Table("users").Paginate(3, 15)
// SELECT * FROM users LIMIT 15 OFFSET 30
```

### Cursor Pagination

`Paginate` counts rows from the start. Each page further in reads and throws
away more rows. A row inserted or deleted between two requests also shifts
every later page, so an API client or an infinite-scroll list skips or
repeats items. `CursorPaginate` pages from a position instead: the sort
values of the last row seen. A page deep in a large table costs what the
first one does, and writes between requests move no page.

```go
// At setup. The key signs the cursors, so it must be at least 32 bytes.
cursors, err := database.NewCursors([]byte(app.EncryptionKey))

func posts(w http.ResponseWriter, r *http.Request) {
	page, err := database.CursorPaginate(r.Context(), cursors,
		database.NewQueryBuilder(db).WithDialect(dialect).
			Table("posts").Where("status", "=", "published"),
		r.URL.Query().Get("cursor"), 20,
		[]database.SortKey{{Column: "published_at", Desc: true}, {Column: "id", Desc: true}},
		func(p Post) []any { return []any{p.PublishedAt, p.ID} })
	if errors.Is(err, database.ErrInvalidCursor) {
		http.Error(w, "invalid cursor", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// page.Items are the posts. page.Next and page.Prev are the cursors of
	// the pages after and before this one, or "" when there is none.
	render(w, page)
}
```

- **The keys are the order.** They must end in a column that is unique for
  the listing, such as `id`, so that two rows never tie. Nothing is added
  for you.
- **Sort keys must be NOT NULL columns.** A NULL value is an error. So is a
  float that is NaN or infinite, and an unsigned value above `MaxInt64`.
- **A cursor is at most 8 KiB.** Sort values that would make a longer one are
  `ErrCursorTooLong` on the page that would issue it, so sort on short
  columns, or fall back to `Paginate` on that error.
- **A string key that is not valid UTF-8 keeps its bytes**, on SQLite `TEXT`
  and MySQL or MariaDB `VARBINARY`. A PostgreSQL `bytea` key is not
  supported: such a value is bound as text, which PostgreSQL refuses, so the
  next page is an error (never a wrong page). Sort on a `text` column there.
- **`values` returns a row's values for the keys, in their order.** It is
  plain Go, and nothing is found by name.
- **Store a `time.Time` key in UTC.** SQLite compares timestamps as text.
  On MySQL and MariaDB, use `DATETIME(6)` to keep sub-second values.
- **The builder keeps its scope.** Its `Where`, `OrWhere`, joins, `Require`
  and `WithTenancy` all apply, and an `OrWhere` cannot widen the cursor's
  condition. The builder is not changed.
- **The builder cannot have `OrderBy`, `Limit`, `Offset` or `Union`.** The
  keys give the order and the page gives the limit.
- **A page is 1 to 1,000 rows** (`MaxCursorPerPage`).
- **A cursor is signed.** A changed or truncated cursor, one signed with
  another key, or one from another table or sort order is
  `ErrInvalidCursor`, before any query runs. Answer it with 400.
- **A cursor is not encrypted.** Its sort values can be read by whoever
  holds it, so do not sort on a column the user may not see.

---

## Aggregates

### Count

```go
count, err := qb.Table("users").Where("active", "=", true).Count(ctx)
// SELECT COUNT(*) FROM users WHERE active = ?
```

### Exists

```go
exists, err := qb.Table("users").Where("email", "=", email).Exists(ctx)
if exists {
    // User with this email already exists
}
```

---

## Insert, Update, Delete

### Insert

```go
result, err := qb.Table("users").Insert(ctx, map[string]interface{}{
    "name":  "John Doe",
    "email": "john@example.com",
    "age":   30,
})
// INSERT INTO users (name, email, age) VALUES (?, ?, ?)
```

### Insert and get the id

```go
id, err := qb.Table("users").InsertGetID(ctx, database.Values(user))
```

PostgreSQL drivers do not implement `LastInsertId`, so on `DialectDollar` this
appends `RETURNING id`; elsewhere it uses `LastInsertId`. For an integer key
with another name, `InsertGetKey(ctx, "tag_id", data)`.

`LastInsertId` is the generated value only: on SQLite it is the rowid (the key
for an `INTEGER PRIMARY KEY` only), and on MySQL 0 for a table without
`AUTO_INCREMENT`. To read the key as written, whatever gave it its value (a
default, a trigger, `gen_random_uuid()`), use `InsertReturning`, which needs
`RETURNING` (PostgreSQL, SQLite 3.35+, MariaDB 10.5+; not MySQL):

```go
var key any
err := qb.Table("codes").InsertReturning(ctx, "num", &key, data)
```

`database.Values` turns a struct into the column map `Insert` and `Update`
take, by the same `db` tags `All` reads. A field tagged `omitempty` is left out
while it holds its zero value, which is how the id is left to the database.

### Update

```go
result, err := qb.Table("users").
    Where("id", "=", 1).
    Update(ctx, map[string]interface{}{
        "name": "Jane Doe",
        "age":  31,
    })
// UPDATE users SET name = ?, age = ? WHERE id = ?

rowsAffected, _ := result.RowsAffected()
```

### Delete

```go
result, err := qb.Table("users").Where("id", "=", 1).Delete(ctx)
// DELETE FROM users WHERE id = ?
```

---

## Transactions

The transaction is bound to `ctx`: if it is cancelled before the function
returns, the transaction is rolled back.

`tx` is one builder for the whole function. Each `tx.Table(...)` starts a new
statement, so the conditions of one do not carry into the next.

```go
err := qb.Transaction(ctx, func(tx *database.QueryBuilder) error {
    // All operations use the same transaction
    _, err := tx.Table("accounts").
        Where("id", "=", fromAccountID).
        Update(ctx, map[string]interface{}{
            "balance": fromBalance - amount,
        })
    if err != nil {
        return err // Rollback
    }

    _, err = tx.Table("accounts").
        Where("id", "=", toAccountID).
        Update(ctx, map[string]interface{}{
            "balance": toBalance + amount,
        })
    if err != nil {
        return err // Rollback
    }

    // Record transfer
    _, err = tx.Table("transfers").Insert(ctx, map[string]interface{}{
        "from_account": fromAccountID,
        "to_account":   toAccountID,
        "amount":       amount,
    })

    return err // Commit if nil, rollback otherwise
})
```

---

## Union Queries

```go
admins := qb.Table("users").Where("role", "=", "admin")
mods := database.NewQueryBuilder(db).Table("users").Where("role", "=", "moderator")

// UNION (removes duplicates)
users, err := database.All[User](ctx, admins.Union(mods))

// UNION ALL (keeps duplicates)
users, err := database.All[User](ctx, admins.UnionAll(mods))
```

---

## Soft Deletes

Nothing is filtered for you: exclude soft-deleted rows where you read them,
or put it in a scope.

```go
users, err := database.All[User](ctx, qb.Table("users").WhereNull("deleted_at"))
// SELECT * FROM users WHERE deleted_at IS NULL
```

### Soft Delete a Record

```go
qb.Table("users").Where("id", "=", 1).SoftDelete(ctx)
```

### Restore a Soft-Deleted Record

```go
qb.Table("users").Where("id", "=", 1).Restore(ctx)
// UPDATE users SET deleted_at = NULL WHERE id = ?
```

### Only Soft-Deleted Records

```go
trashed, err := database.All[User](ctx, qb.Table("users").OnlyTrashed())
// SELECT * FROM users WHERE deleted_at IS NOT NULL
```

### Force Delete (Permanent)

```go
qb.Table("users").Where("id", "=", 1).ForceDelete(ctx)
// DELETE FROM users WHERE id = ?
```

---

## Query Scopes

Scopes are reusable query constraints. A scope is a function that adds
conditions like any other call, so a scope built from `Where` is part of the
flat chain and an `OrWhere` after it can step around it. A scope that must
hold, such as a tenant filter, uses `Require` (see
[Required Conditions](#required-conditions-scoping)).

### Define Scopes

```go
// Custom scope
func ActiveUsers(qb *database.QueryBuilder) *database.QueryBuilder {
    return qb.Where("active", "=", true)
}

func RecentlyCreated(qb *database.QueryBuilder) *database.QueryBuilder {
    return qb.Where("created_at", ">", time.Now().AddDate(0, 0, -7))
}
```

### Use Scopes

```go
users, err := database.All[User](ctx, qb.Table("users").
    Scope(ActiveUsers, RecentlyCreated))
// SELECT * FROM users WHERE active = ? AND created_at > ?
```

### Built-in Scopes

```go
// Active records
qb.Table("users").Scope(database.Active)
// WHERE active = true

// Recent first
qb.Table("posts").Scope(database.Recent)
// ORDER BY created_at DESC

// Oldest first
qb.Table("posts").Scope(database.Oldest)
// ORDER BY created_at ASC

// Published content
qb.Table("posts").Scope(database.Published)
// WHERE published = true AND published_at IS NOT NULL

// Draft content
qb.Table("posts").Scope(database.Draft)
// WHERE published = false
```

---

## Chunking Large Results

Process large result sets in memory-efficient chunks.

### Chunk by Offset

```go
err := qb.Table("users").Chunk(ctx, 100, func(rows *sql.Rows) bool {
    for rows.Next() {
        var user User
        rows.Scan(&user.ID, &user.Name, &user.Email)
        // Process user
    }
    return true // Continue processing, return false to stop
})
```

### Chunk by ID

More efficient for large tables with indexed IDs:

```go
err := qb.Table("users").ChunkByID(ctx, 100, "id", func(rows *sql.Rows) bool {
    // Process chunk
    return true
})
```

---

## Relationship Helpers

### Has Many

```go
// Get all posts for a user
posts, err := database.All[Post](ctx, qb.HasMany("posts", "user_id", userID))
```

### Belongs To

```go
// Get the user for a post
user, err := database.One[User](ctx, qb.BelongsTo("users", "id", post.UserID))
```

### Eager Loading: a list without N+1

`HasMany` and `BelongsTo` load the relation for one parent. Calling them in a
loop over 50 posts runs 51 queries. `LoadMany` and `LoadOne` load the relation
for every parent at once, with one `WHERE column IN (...)` query per 500
distinct keys:

```go
posts, err := database.All[*Post](ctx, qb().Table("posts").OrderBy("id", "DESC").Limit(50))

// has-many: every post gets its comments, or an empty slice.
err = database.LoadMany(ctx, qb().Table("comments").OrderBy("id", "ASC"), posts, "post_id",
	func(p *Post) int64 { return p.ID },         // the parent's key
	func(c *Comment) int64 { return c.PostID },  // the child's foreign key
	func(p *Post, cs []*Comment) { p.Comments = cs })

// belongs-to: set runs for each post whose author exists.
err = database.LoadOne(ctx, qb().Table("users"), posts, "id",
	func(p *Post) (int64, bool) { return p.AuthorID.Int64, p.AuthorID.Valid }, // false: no author
	func(u *User) int64 { return u.ID },
	func(p *Post, u *User) { p.Author = u })
```

- **The functions are typed.** There is no relation registry and no field
  found by name: the three functions say how to read a parent's key, read a
  child's key, and attach the result.
- **The builder you pass is a query like any other.** Its `Where`, `OrderBy`
  (each parent's children come in that order), joins, `Require` scope and
  `WithTenancy` scope all apply. A builder scoped with `auth.ScopeTo` stays
  scoped. The keys are required outside its own conditions, so an `OrWhere`
  in it cannot reach other parents' rows. The builder itself is not changed.
- **`LoadMany` calls `set` for every parent,** in order. Each parent gets a
  slice of its own: an empty, non-nil one when it has no children.
- **`LoadOne` calls `set` only when the related row exists.** If several rows
  share a key, the first in the builder's order wins.
- **Soft delete is not added for you.** The builder filters deleted rows
  only when it says so: add `.WhereNull("deleted_at")` to leave them out.
- **A join works.** Name the column with its table, such as
  `"comments.post_id"`, when the join makes it ambiguous.
- **No parents, no query.** An empty list, or parents with no key, run
  nothing. Every check still applies: a builder error, a missing table or
  function, and a tenant-owned table with no tenant in `ctx` are errors with
  no parents too.
- **Refused before any query runs:** a builder with `Limit`, `Offset` or
  `Union` gets `ErrEagerLimit`. The limit would apply to all parents together,
  not to each one.

---

## Models in an Application

`tjo make model Post` (or `tjo make model posts` after running `tjo migrate`)
reads the table's columns from the configured database when the table exists
and writes both the row struct with `db` tags (`data/post.go`) and a generated
column-constants file (`data/post_columns.go`, with `PostID`, `PostTitle`, and
`PostColumns`). `NUMERIC` and `DECIMAL` columns map to `string` rather than
`float64` so exact decimal values such as prices are not rounded. After later
migrations, run `tjo make columns [table]` to regenerate only the constants
file without touching the hand-edited model; `tjo doctor` reports any
generated `*_columns.go` file that has drifted from the database.

```go
type Post struct {
    ID        int       `db:"id,omitempty"`
    Title     string    `db:"title"`
    CreatedAt time.Time `db:"created_at"`
    UpdatedAt time.Time `db:"updated_at"`
}

type PostModel struct {
    db DB
}

func (m PostModel) Find(ctx context.Context, id int) (*Post, error) {
    return database.One[*Post](ctx, m.db.Table("posts").Where(PostID, "=", id))
}
```

`DB` is the application's handle (`data/db.go`): the connection pool and the
dialect, built once at startup by `data.NewDB` and handed to every model by
`data.New`. A handler calls `h.Models.Posts.Find(r.Context(), id)`. There is no
package-level session, and a builder created without a connection returns
`database.ErrNoConnection` rather than panicking.

---

## Raw Queries

When you need full SQL control:

```go
// Raw select
rows, err := qb.Raw(ctx,
    "SELECT * FROM users WHERE created_at > ? AND role IN (?, ?)",
    startDate, "admin", "moderator",
)

// Raw execute
result, err := qb.RawExec(ctx,
    "UPDATE users SET login_count = login_count + 1 WHERE id = ?",
    userID,
)
```

---

## Debug: View Generated SQL

```go
sql, params, err := qb.Table("users").
    Select("id", "name").
    Where("active", "=", true).
    OrderBy("name", "ASC").
    ToSQL()

fmt.Println("SQL:", sql)
// SQL: SELECT id, name FROM users WHERE active = ? ORDER BY name ASC

fmt.Println("Params:", params)
// Params: [true]
```

---

## Security Features

The query builder includes built-in SQL injection protection:

1. **Identifier Validation**: Table names, column names, and join conditions are validated against safe patterns
2. **Parameterized Queries**: All values are passed as parameters, never interpolated into SQL
3. **Operator Whitelist**: Only known-safe SQL operators are allowed

```go
// This is safe - values are parameterized
qb.Table("users").Where("name", "=", userInput)

// These will error - invalid identifiers
qb.Table("users; DROP TABLE users--")  // Error: invalid table name
qb.Where("name; --", "=", "test")       // Error: invalid column name
qb.Where("name", "EVIL", "test")        // Error: invalid operator
```

---

## Complete Example

```go
package main

import (
    "context"
    "database/sql"
    "log"
    "time"

    "github.com/jimmitjoo/tjo/database"
    _ "github.com/jackc/pgx/v5/stdlib"
)

type User struct {
    ID     int64  `db:"id,omitempty"`
    Name   string `db:"name"`
    Email  string `db:"email"`
    Role   string `db:"role"`
    Active bool   `db:"active"`
}

func main() {
    db, _ := sql.Open("pgx", "...")

    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()

    // WithDialect is required for PostgreSQL: its wire protocol accepts only
    // $1, $2, ... and rejects the ? placeholders the builder emits by default.
    users := func() *database.QueryBuilder {
        return database.NewQueryBuilder(db).WithDialect(database.DialectDollar).Table("users")
    }

    // Create user
    userID, err := users().InsertGetID(ctx, database.Values(User{
        Name: "Alice", Email: "alice@example.com", Role: "user", Active: true,
    }))
    if err != nil {
        log.Fatal(err)
    }
    log.Printf("Created user %d", userID)

    // Query with conditions
    active, err := database.All[User](ctx, users().
        Where("role", "=", "user").
        Where("active", "=", true).
        OrderBy("created_at", "DESC").
        Limit(10))
    if err != nil {
        log.Fatal(err)
    }
    for _, u := range active {
        log.Printf("User: %d - %s (%s)", u.ID, u.Name, u.Email)
    }

    // Transaction
    err = users().Transaction(ctx, func(tx *database.QueryBuilder) error {
        // Deactivate user
        _, err := tx.Table("users").
            Where("id", "=", userID).
            Update(ctx, map[string]interface{}{"active": false})
        if err != nil {
            return err
        }

        // Log the action
        _, err = tx.Table("audit_log").Insert(ctx, map[string]interface{}{
            "user_id": userID,
            "action":  "deactivated",
        })
        return err
    })
    if err != nil {
        log.Fatal(err)
    }
}
```

---

## Allowlisted Sorting and Filtering (`ListSpec`)

When exposing list endpoints driven by URL query parameters (`?sort=-created_at&status=paid&total_min=100`), use `database.ListSpec` instead of passing query parameters directly to `OrderBy` or `Where`:

```go
list := database.ListSpec{
    Sort: []string{"created_at", "total", "id"},
    Filters: map[string]database.Filter{
        "status":     database.OneOf("pending", "paid", "cancelled"),
        "tag":        database.In.Max(50),
        "total":      database.RangeInt,   // ?total_min=100&total_max=5000
        "created_at": database.RangeTime,  // ?created_at_min=2026-01-01&created_at_max=2026-01-31
        "sku":        database.Prefix,     // LIKE with escaped %, _, !
        "paid":       database.Bool,
    },
    Default:        "-created_at,id", // end with a unique column for stable pagination
    DefaultPerPage: 20,
    MaxPerPage:     100,
    Ignore:         []string{"cursor", "utm_*", "_"},
}

qb, err := list.Apply(db.Table("orders"), r.URL.Query())
```

- **Fail closed:** unlisted query keys, unlisted or malformed `sort=` columns, wrong-typed range values, inverted ranges (`min > max`), and `per_page > MaxPerPage` return `*database.ListSpecError` (wrapping `database.ErrInvalidListParam`). `api.Handle` automatically turns `*database.ListSpecError` into a `400 Bad Request` (`INVALID_LIST_PARAM`) response.
- **Safe composition:** `Apply` clones the builder and attaches filters as a single parenthesized required group, so `WithTenancy`, `auth.ScopeTo`, and caller `OrWhere` clauses never leak rows across tenants. Use `ApplyFilters` (filters only, no `ORDER BY`/`LIMIT`/`OFFSET`) before calling `Count(ctx)` on PostgreSQL.
- **Database collations:** `Prefix` and `Contains` use `LIKE ... ESCAPE '!'`. Matching is case-sensitive on PostgreSQL (and for non-ASCII characters on SQLite) and case-insensitive under MySQL and MariaDB default `_ci` collations.
- **Tracking and cursor parameters:** list exact names or `prefix*` patterns in `Ignore` (for example `utm_*`, `_`, `cursor`) so analytics or cache-busting query keys are accepted without weakening the allowlist.

---

## Best Practices

1. **Pass the Request's Context**: `r.Context()` in a handler, so a client that goes away stops its query
2. **Use Scopes for Reusability**: Create scopes for common query patterns
3. **Use Transactions for Multi-Step Operations**: Wrap related operations in transactions
4. **Use Chunking for Large Data Sets**: Process large result sets in chunks to avoid memory issues
5. **Check Errors**: Always check for errors from All, One, ToSQL and the write methods
6. **Use Parameterized Queries**: Never concatenate user input into SQL strings

