# The admin panel and the ops dashboard

Two screens that most applications end up building by hand, and one of the
reasons people choose a framework rather than a router.

## Three lines

```go
import (
    "github.com/jimmitjoo/tjo/admin"
)

panel := admin.New(admin.Config{
    DB:         app.Data.DB.Pool,
    Driver:     app.Config.Database.Type,
    Authorizer: rules,          // see below; there is no permissive default
    CSRFToken: func(r *http.Request) string {
        return tjo.CSRFToken(app.HTTP.Session, r)
    },
})
panel.Register(admin.Resource{Model: data.User{}, Table: "users"})

mux.Mount("/admin", http.StripPrefix("/admin", panel.Handler("/admin")))
```

That is a list with search, per-column filters, sorting and pagination, and a
form with an input per column. Field types, labels and which columns are
searchable are read off the struct.

A record is `/r/<resource>/<key>`, and the create form is
`/new/<resource>`, outside `/r/<resource>/`, so a record keyed `new` is shown
like any other. `/r/<resource>/new`, where the form used to be, is a 303 to
`/new/<resource>` with its query kept, unless a record is keyed `new`. A
resource keyed by a whole number is never looked up for it.

`CSRFToken` is what lets the panel's forms through tjo's CSRF middleware:
every POST form it renders, and the ops dashboard's retry and discard forms,
carries the token as a hidden `csrf_token` field. Mounted on the app's
router without it, every create, update, delete and bulk action is refused
with 403. A panel served outside that middleware can leave it out; it still
refuses cross-origin writes on its own.

## It will not serve without an authorizer

A panel configured with no `Authorizer` answers 404 to every request. This is
not a bug to work around: the failure mode of a permissive default is a CRUD
interface to the entire database, published by someone who was going to
configure it later.

```go
// Development.
Authorizer: admin.AllowAll,

// Production, using the auth package's roles.
Authorizer: admin.RoleAuthorizer(store, auth.DefaultPermissions(),
    func(ctx admin.Context) (orgID, accountID string, err error) {
        session := app.HTTP.Session
        org := session.GetString(ctx, "organizationID")
        account := session.GetString(ctx, "userID")
        if org == "" || account == "" {
            return "", "", admin.ErrUnauthenticated
        }
        return org, account, nil
    },
    admin.DefaultPermissions()),
```

Anything more specific is a function:

```go
Authorizer: admin.AuthorizerFunc(func(ctx admin.Context, q admin.Query) error {
    // q.Action is list/view/create/update/delete, or run:<name> for an
    // action (see Row and bulk actions).
    // q.Record is the row, for a per-record rule; q.Model is the same row
    // as the resource's Model type.
    // q.Field is set when the question is about one column: see Field
    // permissions below.
    if q.Record != nil && q.Record["organization_id"] != currentOrg(ctx) {
        return admin.ErrForbidden
    }
    // An action is refused unless it is named here, or every action added
    // to a resource later is granted to everyone this function lets in.
    if strings.HasPrefix(string(q.Action), "run:") && q.Action != admin.RunAction("publish") {
        return admin.ErrForbidden
    }
    return nil
}),
```

A function that refuses what it forbids and allows the rest grants every
`run:` action it does not mention, so it says which actions it grants and
refuses the others, as above. `RoleAuthorizer` refuses an action its map
does not name on its own, and so does a policy that returns false for an
ability it does not know.

An anonymous visitor gets 404 (`admin.ErrUnauthenticated`); a known account
without the permission gets 403 (`admin.ErrForbidden`). Hiding the panel from
someone already looking at it buys nothing.

## Field permissions

The authorizer is asked about columns as well as records. `Query.Field` names
the column: `ActionView` with a `Field` asks whether it may be read,
`ActionCreate` or `ActionUpdate` with a `Field` whether it may be written. An
authorizer that ignores `Field` answers the same as for the record, which is
why this costs nothing to an application that does not need it.

The panel asks once per request, for every visible column, and uses that one
answer on every surface that touches a column:

- the list's cells, its sort (`?sort=`), its filters (`?f_<column>=`), the
  search box (`?q=`) and the search box's column count;
- the CSV export's columns and its filters;
- the form's inputs, and the fields a POST may carry;
- a has-many block on the edit screen, and a belongs-to column's labels,
  judged by the *related* resource when one is registered for that table (or
  named by the relation's `Resource`): no `ActionList` on it and there is no
  block (and the belongs-to is a plain key input), rows it refuses to
  `ActionView` are left out, and a label column it refuses shows the key
  instead (see [Relations](#relations));
- the history, whose entries keep every change and show only the columns this
  person may read on this record.

A refused column that is still a filter, a sort key or a search column is the
column itself, read a character at a time from which rows come back. That is
why there is one answer and not one check per screen.

```go
Authorizer: admin.AuthorizerFunc(func(ctx admin.Context, q admin.Query) error {
    if q.Resource == "orders" && q.Field == "email" && !isSupport(ctx) {
        return admin.ErrForbidden // not shown, filtered, sorted, searched or written
    }
    if strings.HasPrefix(string(q.Action), "run:") {
        return admin.ErrForbidden // no action is granted here
    }
    return nil
}),
```

**List surfaces ask with `Record == nil`.** The question there is "this column,
for any record", and a rule that depends on the record must refuse when there
is none: the column then appears on the edit screen only, where the record is
known. Record-dependent column rules are never asked per row on a list.

**A column is writable only where it is readable.** The form cannot offer a
column it may not show.

**Row-level `ActionView` hides a row's content; it is not a boundary for
counts.** A row this person may not view is left out of the list's page and
of the export, but it is counted: in the list's total, and in the count an
export over its limit is refused with. Filters on the columns they may read
narrow that count too, so the count says that such rows exist, and a few
filtered lists say what is in their readable columns (`?f_total.from=9900
&f_total.to=9900` counting one record says one such row has that total).
Column permissions are the confidentiality boundary on a list; a row's
`ActionView` is not one. A policy that needs rows kept secret refuses
`ActionList` on the resource for that person, or keeps those rows out of
the resource's table (a view, or a separate table).

### Writes are refused, not ignored

A POST that carries a column this person may not write is answered with 403
and nothing is written, on create and on update: not that column, and not the
rest of the form. Not writable is every reason at once: the authorizer, a
`readonly` field, the primary key, a hidden column, a `ReadOnly` resource. The
panel's own forms render such columns as text, never as inputs, so only a
hand-made request carries one. (Until this release the column was dropped and
the rest saved.)

Only the request body is read: values in the URL's query string are not part
of the form.

A select's value must be one of its `choices`, and a belongs-to key must name a
row that exists and, when the related table is a registered resource, a row
this person may view. Either problem is a 422 with the form redrawn, and
nothing is written. A value unchanged from the stored one is not checked again,
so a record linked to a row this person cannot see can still be saved.

### Typed records for policies

`Query.Model` is the record as a pointer to a new value of the resource's
`Model` type, filled from the row by `db` tag. `admin.PolicyAuthorizer` passes
it as `authz.Resource.Record` (and the row as a map in `Resource.Row`), so a
policy written for the domain type judges the record as stored:

```go
authz.PolicyFor(gate, "articles", func(ctx context.Context, a authz.Actor, ability string, art *models.Article) bool {
    if ability == "delete" {
        return a.HasRole("editor") && art != nil && !art.Published
    }
    return a.HasRole("editor")
})
```

**The panel passes `*Model`. Register the policy for `*Model`, not `Model`.**
Only a pointer tells a question without a record (a list, a create, a column
on a list: `nil`) from a record whose fields are zero. A policy for the value
type still works for single records, but on a list it is given the zero
`Model`: a column rule such as "views is secret on published articles" sees
an unpublished article there and allows the column on every row of the list,
the published ones included. `authz.PolicyFor` takes either way round (a `T`
for a `*T` policy, a `*T` for a `T` one).

The row must fill the model: a column the model names that the row lacks, or a
value that does not fit its field, leaves `Model` nil, and `PolicyAuthorizer`
then passes the map, which `authz.PolicyFor` refuses. That is logged once per
resource, with the column and the two types and never the value. Until this
release `PolicyFor` judged the zero value of the type instead, and a rule such
as "not if it is published" allowed the published one.

### Embedded structs

A struct the model embeds without a `db` tag, exported or not, is read as its
fields, as Go promotes them: they are the panel's columns and they are filled
in the typed record.

- A column is one column however many fields map to it. Its label, kind and
  tags come from the field Go promotes (the shallowest), and **every** field
  mapped to it is filled: the shallower one that shadows a deeper one, the
  deeper one, and two at the same depth that Go will not choose between. A
  policy can read any of them (`m.Base.OwnerID` as well as `m.OwnerID`), and
  a zero one would be an empty owner.
- `hidden`, `readonly` and `nosearch` on the embedded field's own `admin` tag
  reach every field of the struct, and a field's own `show` does not undo
  them. So does any of them on another field mapped to the same column.
  Other tags (`label`, `choices`, a widget) describe one field and stay on
  it.
- An embedded `sql.Scanner` (such as `sql.NullString`) and an embedded struct
  with a `db` tag are one column each, read by their own `Scan`.
- An embedded `*struct` the panel cannot allocate (an unexported one) is a
  row that cannot fill the model, not a record with those fields zero.
- `db:"-"` on the embedded field keeps its fields off the panel; `admin:"hidden"`
  keeps them off every screen while still filling the typed record.

Until this release an embedded struct contributed no columns (or, exported,
one named after the struct), so **an existing model with an embedded struct
gains its fields as columns on upgrade**, shown to anyone the authorizer lets
read the resource. Check embedded models before upgrading.

A policy registered for `map[string]any`, which is what `PolicyAuthorizer`
passed before, is given `Resource.Row`.

## Search and filters

The search box matches the searchable columns this person may read; a
contains filter matches one column. Both are
`database.QueryBuilder.WhereContainsAny`: one group,
`(LOWER(a) LIKE LOWER(?) ESCAPE '!' OR ...)`, ANDed with the filters. So:

- the search never lets a row past the filters (it used to be appended with
  `OR` and did);
- it is case-insensitive on PostgreSQL, MySQL, MariaDB and SQLite alike, with
  one limit: SQLite's `LOWER` folds ASCII only, so on SQLite `Å` and `å` are
  different letters;
- `%`, `_`, `!` and `\` in what was typed match themselves, not any text;
- on MySQL and MariaDB the column's collation decides the rest, and the
  default ones (`utf8mb4_0900_ai_ci`, `utf8mb4_general_ci`) ignore accents
  too: `a` finds `å`, `o` finds `ö`. PostgreSQL and SQLite do not;
- a search with no searchable column this person may read matches nothing.

### Filters

`Resource.Filters` lists the list's filters. Left nil, there is one for each
column of the list (`ListColumns`, or the first `MaxListColumns`) that has a
kind of filter; an empty, non-nil slice is none. A filter names its column
and, optionally, its kind, label and choices:

```go
Filters: []admin.Filter{
    {Field: "status", Choices: statuses},   // choice, with choices the column has not
    {Field: "created_at"},                  // range of dates
    {Field: "total_minor", Label: "Total (minor units)"},
    {Field: "customer_id"},                 // relation
},
```

| Kind | Derived for | URL | Matches |
|---|---|---|---|
| `FilterContains` | text, long text, email, URL | `f_email=ada` | contains, in any letter case, as the search does |
| `FilterChoice` | a column with `choices=` or `Field.Choices` | `f_status=paid&f_status=fulfilled` | one of them, bound as an `IN` list |
| `FilterRelation` | a `belongsTo` | `f_customer_id=7` | one of the keys, bound as an `IN` list |
| `FilterBool` | a boolean | `f_published=1` or `0` | true or false, bound as a Go `bool` |
| `FilterRange` | a number, a decimal, a time | `f_total.from=100&f_total.to=500` | between them, both included |

A contains filter, like the search, takes at most `MaxTextFilterLength`
(200) characters; a longer one is ignored, with the notice.

The key and file columns get none, unless `Filters` names the key with
`FilterRange`. A filter that cannot work (a column the resource does not
show, a column filtered twice, a kind that does not fit the column, a choice
filter with no choices) is an error from `Panel.Err`.

A range takes `.from`, `.to`, or both; `f_total=100` is from 100 to 100.
The column name cannot have a `.` in it, so `f_<column>.from` is never a
column's filter. Its values:

- an integer, or a plain decimal (digits, a point, an exponent), bound as a
  number;
- a date, `2026-12-19`, in `Config.Location` (UTC unless it says otherwise).
  **`to` is the whole of that day:** it is bound as `< the next midnight` in
  that location, so the day's last second is in and the next midnight is
  out, with daylight saving taken into account;
- a time, `2026-12-19T10:30` (what a `datetime-local` input sends), with or
  without seconds, with a space or a `T`, in `Config.Location`; or RFC 3339
  with its own offset. Its `to` is the whole of its minute, or its second. A
  fraction of a second is refused, and so is year 0.
- the ends of the calendar are no bound: the end of `9999-12-31` (year
  10000 in UTC), and a `from` of `0001-01-01` east of UTC (year 0 in UTC).
  Every row is after the first and before the second; a database is never
  sent either.

Times are bound in UTC: a `time.Time` on PostgreSQL, MySQL and MariaDB, and on
SQLite the text `2006-01-02 15:04:05`. SQLite keeps a time as text and
compares text, and that bound sorts correctly against each way a time gets
there: `CURRENT_TIMESTAMP` (`2006-01-02 15:04:05`) and the Go driver's
`time.Time` (`2006-01-02 15:04:05.999999999 +0000 UTC`), which is how the
panel's own form writes one. Both are UTC; **a time an application wrote to
SQLite in another zone, or with a `T`, compares as its text** and is not found
by a range, and nor is one stored as Unix seconds. On PostgreSQL a `TIMESTAMP`
(without time zone) column is compared as the wall-clock time it holds, which
is UTC when the session's `TimeZone` is.

**A value its filter cannot read is dropped, and the list says so**:
`admin.filter_ignored` names the filter (never the value). That is `abc` or
`1.5` for an integer, `1_0`, `0x1p2` or `NaN` for a decimal, `maybe` for a
boolean, `yesterday` or `2026-13-45` for a date, a choice the filter does not
offer, a NUL byte or invalid UTF-8, and a choice or relation value past
`MaxFilterValues` (50). The other filters still apply. An empty value is no
filter at all. One is left: an integer that fits 64 bits and not the column
(`3000000000` for an `INT` on PostgreSQL) is still an error there, because the
panel does not know the column's width.

**A filter on a column the person may not read is ignored exactly like one on
a column that does not exist**: not drawn, not applied, the same rows and the
same count, and no notice, so it cannot be used to read the column from which
rows come back. A relation filter needs `ActionList` on the related resource
too (as its labels do); without it the filter is not there.

The list shows the filters it applies, each with a link to the list without
it, and a link that clears them all. The pager, the column headings and the
export form keep the search and the filters, and the filter form keeps the
sort. A range's two inputs each have their own value's type: a date beside a
date and time stays a date input. The links say each filter canonically:
`f_paid=yes` becomes `f_paid=1`, a key the way the database reads it, a
range's bounds as numbers and dates.

## CSV export

The list has an **Export CSV** button for whoever may export the resource. It
posts the list's query (`POST /export/<resource>?<filters, search and sort>`,
outside `/r/<resource>/`, where `export` would be a record's key)
and downloads the rows the list's filters and search keep, all of them rather
than a page:

```go
admin.Resource{
    Model: shop.Order{}, Table: "orders",
    ExportColumns: []string{"id", "public_id", "status", "email", "total_minor", "created_at"},
    ExportLimit:   50_000,
}
```

**Who may export.** `ActionExport` and `ActionList`, both. `ActionExport` is
not in `DefaultPermissions`, so `RoleAuthorizer` refuses it until the map says
who may:

```go
permissions := admin.DefaultPermissions()
permissions[admin.ActionExport] = auth.PermManageOrg
```

With `PolicyAuthorizer` it is the ability `"export"`. An `AuthorizerFunc` that
refuses some actions and allows the rest grants it, like every action it does
not name: refuse it there by name too. Without it the button is not shown and
the POST is 403. It is a POST, so the application's CSRF middleware stands in
front of it (the button's form carries the token), and the panel's
cross-origin protection refuses it from another site; a link or an image
cannot start one.

**What is in the file.** The columns are `ExportColumns` (every column the
panel shows when empty), less those this person may not read, asked once with
`Record == nil` as on the list. The rows are the ones the filters and search
keep, less those this person may not `ActionView`, each checked. A belongs-to
column is followed by a `<label> label` column with the related row's label,
when this person may read labels there (the related resource's `ActionList`
and its label column; a row they may not view has an empty label); otherwise
there is no label column. The heading is translated as the list's is.

The values are the database's, not the screen's:

- times in UTC, RFC 3339 (`2026-12-19T23:59:59Z`);
- booleans as `true` and `false`, NULL as nothing;
- numbers as their digits. `Field.Format` is not used: **money stays in minor
  units**, which a spreadsheet adds up, where `125,00 kr` is text;
- text as it is, except that a cell (or a heading) starting with `=`, `+`,
  `-`, `@`, a tab or a carriage return gets a `'` first, so a spreadsheet does
  not run it as a formula. `=1+1@example.com` is an address
  `mail.ParseAddress` accepts.

The file starts with a UTF-8 byte order mark (Excel reads UTF-8 without one
as the system's code page), and is sent as `text/csv; charset=utf-8`,
`attachment; filename="<resource>-<yyyymmdd>.csv"` (the day in
`Config.Location`), `Cache-Control: no-store` and
`X-Content-Type-Options: nosniff`.

**Limits.** More rows than `ExportLimit` (default `DefaultExportLimit`,
10 000; at most `MaxExportLimit`, 100 000) is a 422 that says how many match:
the file is never cut short. They are counted before the `ActionView` check,
as the list counts them, so the count is the list's (see Field permissions:
it counts rows the person may not view). A panel runs at most
`MaxConcurrentExports` (2) exports at once; a third is a 429 with
`Retry-After`. Both are a page of the panel with the reason and a link back
to the list as it was. Each page of the file has `ExportWriteTimeout` (2
minutes) to reach the browser: a download that is paused longer than that
is ended, and its slot is free for the next export.

**How it is read.** 500 rows at a time by the key, `WHERE <filters> AND key >
<last> AND key <= <largest> ORDER BY key LIMIT 500`, with the connection
handed back between pages. `<largest>` is the largest key of the rows when the
export begins: rows a busy table gets while it runs are not in it, so the file
is the rows that were counted. The file is in key order, whatever the list was
sorted by: an offset, or a sort on a column that is not unique, repeats and
skips rows when the table changes between pages, and the key does neither. A
time key on SQLite is the exception: the driver reads its text as a time and
binds it back in its own format, which compares as other text than the row
holds, so such a table is read by its `rowid` instead, and the file is in
rowid order. A view or a table `WITHOUT ROWID` keyed by a time on SQLite has
no rowid, and its export is a 500. The largest key and the first page are read
before the file begins, so a database that fails there is a 500 page. Each
page is written and flushed before the next is read; a browser that goes away
stops the export at the next page. A database that fails after the file has
begun breaks the connection off (`http.ErrAbortHandler`), so the browser
reports a failed download rather than keeping one that looks whole; the error
is logged, never sent. So does a panic after the file has begun, whatever
recoverer the application has; a write deadline that cannot be set; a page
that does not get past the last one; and more rows read than were counted by
over a page (rows written below the largest key meanwhile): whatever a driver
does to a key, the export never repeats a page until the memory runs out. The
application's router passes the abort on: `logging.RecoveryMiddleware` is its
only recoverer.

**In the audit trail** every export is an entry: action `export`, the
resource, no record, and `{"query": ..., "rows": ..., "columns": [...]}`
with the query as canonical URL parameters, the number of rows sent, and the
columns' names. It is written when the export ends, also when the browser
went away, with what was sent by then.

## Configuring a resource

Reflection covers most of it. The `admin` tag covers the rest:

```go
type Article struct {
    ID       int    `db:"id,omitempty"`
    Title    string `db:"title"    admin:"required"`
    Body     string `db:"body"     admin:"widget=longtext"`
    AuthorID int    `db:"author_id" admin:"belongsTo=authors.id:name,label=Author"`
    Status   string `db:"status"   admin:"choices=draft|review|published"`
    Cover    string `db:"cover"    admin:"file"`
    Secret   string `db:"secret"`  // hidden: see below
}
```

| Tag | Effect |
|---|---|
| `label=...` | the heading a person sees |
| `hidden` / `show` | keep it off every screen, or override the sensitive-column default |
| `readonly` | rendered, not accepted back |
| `required` | rejects an empty value |
| `search` / `nosearch` | include or exclude from the search box |
| `widget=longtext` | force a textarea; any `FieldKind` works |
| `choices=a\|b\|c` | a fixed dropdown |
| `belongsTo=table.key:label` | a dropdown of another table's rows |
| `file` | an upload, stored through `Config.Uploads` |

### Columns that hold credentials are hidden

`password`, `password_hash`, `token`, `token_hash`, `secret`, `totp_secret`,
`remember_token`, `api_key`, `private_key` and `session_data` are hidden unless
the tag says `show`. An admin panel renders whatever is in the table, so the
alternative default publishes every password hash to whoever can reach it.

### The rest of `Resource`

```go
admin.Resource{
    Model:       data.Article{},
    Table:       "articles",
    Plural:      "Articles",
    Singular:    "article",
    ListColumns: []string{"id", "title", "status"},
    DefaultSort: "created_at",
    DefaultDesc: true,
    PerPage:     50,
    ReadOnly:    false,

    // The list's filters (nil: one per list column), and its CSV export.
    Filters:       []admin.Filter{{Field: "status"}, {Field: "created_at"}},
    ExportColumns: []string{"id", "title", "status", "created_at"},

    HasMany: []admin.HasMany{{
        Title: "Comments", Table: "comments", ForeignKey: "article_id",
        Columns: []string{"id", "author", "created_at"},
    }},

    RowActions: []admin.RowAction{{
        Name: "feature", Label: "Feature", Bulk: true,
        Run: func(ctx admin.Context, id string, _ map[string]any) error { return feature(ctx, id) },
    }},
    BulkActions: []admin.BulkAction{{
        Name: "publish", Label: "Publish", Confirm: true,
        Run: func(ctx admin.Context, ids []string) error { return publish(ctx, ids) },
    }},

    // A line of text under the record's title, for what its columns do not
    // say. Asked on the record's screen only; "" shows nothing.
    Status: func(ctx admin.Context, record map[string]any) string { return refundState(ctx, record) },
}
```

Every selected record is authorized individually before a bulk action runs:
see [Row and bulk actions](#row-and-bulk-actions).

**A record is its key as the database holds it.** A database finds a row
under more than one spelling of its key (`02`, ` 2` and `+2` are 2 to an
integer column, and MySQL reads `2abc` as 2), so once the panel has found the
record it uses the record's own key: the edit screen and its history, an
update's and a delete's audit entry, an action's `Run`, its entry and its
redirect, and a bulk's ids, where two spellings of one record are one id. A
key the database cannot read as one (`abc` for an integer key on
PostgreSQL: invalid input or out of range) is a record that does not exist:
404, with the database's error logged as a warning. Any other database error
is the database failing, not a missing record: a plain 500, logged, without
the database's words.

**A form that cannot be read is refused whole**: more fields than Go parses,
or a body over the server's limit (`http.MaxBytesReader`), is 400 or 413 on
create, update, the bulk form and a page's POST, logged and without Go's
words. Read as far as it got, it would have been saved with fields missing.

**`Status` is not checked against column permissions.** It is the
application's own text, and the panel shows what it returns: a `Status` that
reads a column some people may not read shows that column to them. Ask the
authorizer inside it (`ctx` is the request's), or build it from columns
everyone who may view the record may read.

### Relations

A **belongs-to** column (`belongsTo=table.key:label`, or `Field.Relation`)
holds another table's key, and the panel shows that row's label instead:

```go
FieldOverrides: map[string]admin.Field{
    "customer_id": {Kind: admin.KindSelect, Label: "Customer", Relation: &admin.BelongsTo{
        Table: "customers", Key: "id", Label: "email",
        Resource: "customers", // the registered resource, when it is not the one named after the table
        Limit:    200,         // the dropdown's cap; 0 is DefaultOptionsLimit (500)
    }},
},
```

- **Labels follow the related resource.** A label is shown only to someone who
  may list the related resource, read its label column and view that row;
  anyone else sees the key. The related resource is `Resource` when it is set,
  else the one named after the table, else the first registered on it.
- **A list labels the keys on its page**, with one `WHERE key IN (...)` query per
  belongs-to column, however many rows the related table has.
- **On the form**, a related table with up to `Limit` rows is a dropdown. Past
  `Limit`, the column is an input for the key, with the current row's label
  beside it when it may be read. A posted key is checked either way: it must
  name a row that exists and that the person may view.

A **has-many** block lists, on a record's edit screen, the rows of another table
that point at it:

```go
HasMany: []admin.HasMany{{
    Title:      "Orders",
    Table:      "orders",
    Resource:   "orders",      // the registered resource, when it is not the table's
    ForeignKey: "customer_id",
    Columns:    []string{"public_id", "status", "total_minor", "created_at"},
    OrderBy:    "created_at",  // default: the related key
    Desc:       true,          // descending; the default order (the key) is always descending
    Limit:      25,            // 0 is DefaultHasManyLimit
    Add:        true,          // an "Add <singular>" button
}},
```

With a registered related resource, the block is that resource's:

- it needs `ActionList` on it, or there is no block;
- it needs the foreign key to be readable, or there is no block: the block says
  which rows point at this record, and that is the foreign key;
- its columns are the ones it lets this person read;
- its rows are the ones it lets them view, and each links to its own screen.

The rows are ordered before `Limit` cuts them: by `OrderBy`, or by the related
key, descending (the newest first). `OrderBy` on a column the person may not
read is not used, and the key, descending, is. For a table that is not a
registered resource there is no default order; set `OrderBy`. A relation that
names a resource the panel does not have, an `OrderBy` that resource lacks, an
`OrderBy` named like a credential (`password`, `token`, `secret` and the like,
which are never shown either), a `ForeignKey` that registered resource does
not show (`Hidden`, or not one of its fields: the block would be shown to
nobody), or `Add` without a registered resource is an error from `Err` and
`Handler`.

**`Add`** shows an "Add &lt;singular&gt;" button to someone who may create the
related resource and write its foreign key. It opens
`/new/<related>?<foreign key>=<id>&return=<resource>/<id>`:

- The create form starts with the foreign key filled in. Any column the person
  may write on a new record can be filled in from the form's URL this way.
  That is only where the form starts: the POST is read and checked like any
  other.
- **`return`** sends the save, and the form's back and cancel links, to that
  record. It is read as a registered resource and an id, and the panel builds
  the URL itself. Anything else is ignored and the save goes to the list as
  usual: another host, `//`, `..`, an unknown resource, a `/`, `\`, `%` or
  control character in the id, or a `return` longer than 512 bytes. A
  redirect that goes wherever a link says is a phishing page's best friend.
  Each row of a has-many block links with a `return` too, so the edit screen
  it opens saves, and deletes, back to the record the block is on (a delete
  that would return to the row it deleted goes to the list, also when the
  return names another resource on the same table).

Has-many is a list with links, not an inline formset: rows are created and
edited on their own screens.

### `Format`: how a value reads

`Field.Format func(any) string` renders a stored value for reading. Money kept
in minor units is the usual reason:

```go
FieldOverrides: map[string]admin.Field{
    "total_minor": {Label: "Total", Format: func(v any) string { return formatMoney(v) }},
},
```

It is used for list cells, for a field the form shows read only, and for the
cells of a has-many block (with the related resource's fields). It is **never**
used for an input. An input's value is posted back and parsed as the column's
kind, so a formatted value there would be written back as text or refused. It
is not called for NULL, which renders empty. It has no tag; set it in
`FieldOverrides`, which copies it. Mind the booleans below when you do.

### `FieldOverrides` replaces the booleans

An override sets `Label`, `Kind`, `Relation`, `Choices` and `Format` only when
they are given, and takes `Hidden`, `ReadOnly`, `Required` and `Searchable` **as
written**, false included. So an override that only meant to change a label
also un-hides a sensitive column, makes a `readonly` one writable, and takes
the column out of the search box:

```go
// Un-hides token, if it was hidden, and stops it being searchable.
FieldOverrides: map[string]admin.Field{"token": {Label: "API token"}},

// What was meant: say every boolean.
FieldOverrides: map[string]admin.Field{"token": {Label: "API token", Hidden: true}},
```

That is deliberate (a false that could not be written would make un-hiding a
column impossible), and it is also the easiest way to publish a column by
accident. Prefer the `admin` tag for one change, and write all four booleans in
an override.

## Row and bulk actions

An action is something staff do to a record that is not editing a column:
mark an order sent, refund it, resend its receipt, publish a product. A
`RowAction` is done to one record from its screen, and, with `Bulk`, to the
rows selected on the list; a `BulkAction` is done to all the selected rows in
one call.

```go
admin.Resource{
    Model: shop.Order{}, Table: "orders", ReadOnly: true,
    RowActions: []admin.RowAction{{
        Name:  "refund",
        Label: "Refund",
        Danger: true, Confirm: true, Question: "Refund this order in full?",
        // Whether it applies to this record now. Asked to draw the
        // button, and again when it is posted.
        When: func(ctx admin.Context, record map[string]any) bool {
            return record["status"] == "paid"
        },
        Run: func(ctx admin.Context, id string, record map[string]any) error {
            err := orders.Refund(ctx, id)
            if errors.Is(err, orders.ErrAlreadyRefunded) {
                return admin.Problem("This order has already been refunded")
            }
            return err
        },
    }},
}
```

- **Name** is the URL segment and the permission: one to 28 (`MaxActionName`)
  of `a-z`, `0-9` and `_`, unique among the resource's row and bulk actions,
  and not `delete`. `run:` and the name is the audit trail's action, which is a
  `VARCHAR(32)` on MySQL and MariaDB; a longer name would make every entry of
  the action fail to be written, so it is an error from `Panel.Err` and
  `Handler`, as are a duplicate and a missing `Run`.
- **Label** is the button (the name, humanised, when empty). **Danger** draws
  it as a destructive one. **Confirm** asks first, with **Question**, or the
  catalogue's `admin.action_confirm` (`{label} this {resource}?`) on the
  record's screen and `admin.bulk_action_confirm` (`{label} the selected
  records?`) on the list. The question is a `data-confirm` attribute, so it
  works under the production CSP.
- **When** reports whether the action applies to the record now. Nil applies
  to every record. It must not write anything.
- **Run** does it. The panel has found the record, authorized it and asked
  `When` before calling it.

### Who may run an action

The permission is `admin.RunAction(name)`, which is `"run:" + name`, asked
about the record (with `Query.Record` and `Query.Model` set, as for an
update). `DefaultPermissions` maps no action, `RoleAuthorizer` refuses (and
logs, once) an action its map does not name, and a policy refuses an
ability it does not know when it ends in `return false`, so with either an
action added to a resource is refused to everyone until somebody writes
down who may run it. An `AuthorizerFunc` grants what it does not refuse:
refuse the `run:` actions it does not name (see
[the example above](#it-will-not-serve-without-an-authorizer)).

```go
permissions := admin.DefaultPermissions()
permissions[admin.RunAction("refund")] = auth.PermManageOrg
```

With `PolicyAuthorizer` the ability is the same string, `"run:refund"`, on
the resource's policy. The record's screen shows the actions this person may
run on this record whose `When` is true, and no others; the list's bar shows
a bulk action when it may be run on at least one row of the page, and a
checkbox on each row something in the bar may be done to.

A `ReadOnly` resource still runs its actions, for whoever may run them: it
is the usual shape for a table that changes only through the application's
own code, like orders. Create, update and delete stay refused there.

### What happens on the POST

`POST {mount}/r/{resource}/{id}/run/{name}`, with the CSRF token like every
other form the panel posts:

1. An action, resource or record that does not exist is 404.
2. `RunAction(name)` on the record, refused: 403 to a known account, 404 to
   an anonymous one, and `Run` is not called.
3. `When` false: 422 on the record's screen ("does not apply to this record
   now"), and `Run` is not called. Asked on the POST, because a button that
   was not drawn is a suggestion to the browser, not a rule.
4. `Run`. Success is a 303 back to the record with `?ran=<name>`, which the
   screen reports with the action's label (a `ran` that names no row action of
   the resource is ignored: the URL is a link anybody can send). An error is
   422 on the record's screen.

**Only a `Problem`'s text is ever shown.** `admin.Problem("This order has
already been refunded")` is shown as written. Any other error, wrapped or not,
is shown as "{label} did not work. The reason is in the server's log." and
logged with `slog` (the resource, the action, the record's key and the
error): an error can carry a query, a provider's answer or another
customer's data. No
error text, a `Problem`'s included, goes into a URL. Someone who may run the
action but not view the record gets the text alone, not the record's screen.

### Bulk

`POST {mount}/bulk/{resource}` (outside `/r/{resource}/`, where `bulk` would
be a record's key) with `action=<name>` and the selected `ids`,
read from the body only (at most `MaxPerPage` different ids, refused with 404
before any is looked up; each record once however often, and however it is
spelt, it is posted):

- **Every selected record is authorized before anything runs.** One refused
  id, anywhere in the selection, is 403 and nothing runs; an id that does not
  exist is 404. A bulk action that checked once, or ran until it met a
  refusal, would be a way around per-record permissions.
- A row action with `Bulk` then asks `When` of each record, **skips** those it
  is false for, and runs the rest one by one. A `BulkAction` runs once, over
  all of them; its error counts every row as failed.
- The list is told the counts as integers, `?ran=<name>&ok=N&failed=N&skipped=N`,
  and says them with `admin.bulk_ran`. Counts that are not integers between 0
  and `MaxPerPage`, or a name the list does not offer, say nothing.
- `delete` is the bulk delete, checked with `ActionDelete` and refused on a
  `ReadOnly` resource.

### In the audit trail

One entry per record an action ran on: action `run:<name>`, changes
`{"result": "ok"}` or `{"result": "failed"}`. Failures are recorded too, and
no error's text is: the trail is shown on the record's screen, and the panel
does not show error text. A skipped record has no entry, because nothing was
done to it. The history shows the entry as `run:refund` with `result: ok`.

### `BulkAction` is checked with `RunAction` (breaking)

Before #172 a `BulkAction` was checked with `ActionUpdate` on each selected
record, so whoever could edit a record could run every bulk action on it.
It is now checked with `RunAction(Name)`, like a row action. Under
`RoleAuthorizer`, and a policy that answers false to what it does not know,
that is closed until granted: a deployment that grants nothing for it
refuses it, with 403, the list no longer offers it, and `RoleAuthorizer`
logs the unmapped action once.
**An `AuthorizerFunc` is what you wrote**: one that refuses some actions and
allows the rest (refuse `create`, `update` and `delete` to a viewer, say)
now grants every bulk action to whoever it lets in, where `ActionUpdate`
used to refuse them. It is audited as `run:<name>` with the result,
where it used to be `update` with `{"bulk_action": "<name>"}` (old entries
still show). Its name follows the row action rules above.

To upgrade:

1. Grant each bulk action to whoever ran it before: with `RoleAuthorizer`,
   `permissions[admin.RunAction("publish")] = auth.PermWrite` (what
   `ActionUpdate` maps to in `DefaultPermissions`); with a policy, allow
   `"run:publish"` where it allowed `"update"`; with an `AuthorizerFunc`,
   answer `q.Action == admin.RunAction("publish")`.
2. In an `AuthorizerFunc` that allows what it does not refuse, refuse the
   actions it does not grant, before its final `return nil`:

   ```go
   if strings.HasPrefix(string(q.Action), "run:") && q.Action != admin.RunAction("publish") {
       return admin.ErrForbidden
   }
   ```
3. Rename an action whose name is not 1 to 28 of `a-z`, `0-9` and `_`, or
   the panel refuses to serve (`Panel.Err` says which).
4. A `Confirm` bulk action asks the catalogue's `admin.bulk_action_confirm`
   (#277), or its new `Question`, instead of fixed English; the text in the
   English catalogue is unchanged.

## Uploads

```go
fs, ok := app.Data.Files.Get("minio")
if !ok {
    return errors.New("minio filesystem is not registered")
}
panel := admin.New(admin.Config{
    DB:         app.Data.DB.Pool,
    Driver:     app.Config.Database.Type,
    Authorizer: rules,
    Uploads: admin.FileStore{
        FS:                fs,
        Folder:            "covers",
        AllowedExtensions: []string{".png", ".jpg", ".webp"},
    },
})
```

`AllowedExtensions` is empty by default and that is a decision to make
deliberately: a panel that accepts `.html` is a way to host an attacker's page
on your origin, and `.svg` is the same thing with a friendlier extension.

## The audit trail

On by default when a `DB` is configured, backed by `activity.Log` in
`tjo_activity`. One row per write, with the columns that changed (never whole
records, which would put copies of the hidden columns in a second table),
redacted by `redact` and tagged with the request's ID. Admin writes are stored
under an `"admin."` action prefix (`admin.create`, `admin.update`,
`admin.delete`, `admin.export`, `admin.run:<name>`), stripped back to
`admin.Action` when read through `admin.Audit`. The edit screen's history
shows each entry's changes only for the columns the person may read on that
record. An action is one `run:<name>` entry per record with its result, and
never an error's text (see [In the audit trail](#in-the-audit-trail)).

```go
panel.Audit().Migrate(ctx)     // once
panel.Audit().Retain = 90 * 24 * time.Hour
panel.Audit().Prune(ctx)       // from the scheduler
```

`admin.Audit.For` (and the edit screen's history) reads from the shared
`tjo_activity` table, so application activity entries about the same record
(such as `order.cancelled`) appear alongside admin entries, with changed
columns still filtered by field permissions. `Prune` deletes only `"admin."`
entries older than `Retain`, leaving application entries untouched. To share
a pre-configured `*activity.Log` (custom table, clock or redactor), pass
`admin.NewAuditOn(db, log)` in `admin.Config.Audit`. Applications upgrading
from a pre-v0.24 `tjo_admin_audit` table can call
`panel.Audit().CopyFrom(ctx, "tjo_admin_audit")` after migrating
`tjo_activity`: each batch is recorded into `tjo_activity` (preserving
timestamps and redacting change values) and deleted from the legacy table in
the same transaction, leaving `tjo_admin_audit` empty so re-running after an
interruption or a GDPR erasure never duplicates or resurrects rows.

On a tenanted panel (`Config.Tenancy` set), the default `Audit` created by
`admin.New` enables `TenantOwned()`, so unscoped audit reads and writes fail
closed with `activity.ErrNoTenant`. `RequestTenant` writes stamp the request's
tenant and scope `Audit.Recent`, `Audit.For`, `Audit.ForTenant` and the edit
screen's history to that tenant alone. `CrossTenant` row writes (create,
update, delete, row actions and bulk actions) stamp the record's own tenant
column so a customer's `RequestTenant` back office sees operator edits to its
records, while cross-tenant exports leave `Tenant` empty. An update in a
`CrossTenant` panel that moves a record from tenant `a` to tenant `b` stamps
the entry with `b` (the updated tenant), so `a`'s trail does not show the
record leaving.

Give it an actor or the trail records the action and not who took it:

```go
Actor: func(ctx admin.Context) string {
    return app.HTTP.Session.GetString(ctx, "userEmail")
},
```

## Dashboard metrics

The panel's front page can start with cards, each one figure: the orders
placed today, the revenue of the month, what waits for someone.

```go
panel.AddMetric(admin.Metric{
    Name:     "awaiting_fulfilment",
    Label:    "Awaiting fulfilment",
    Resource: "orders",
    Fields:   []string{"status"},
    Link:     "r/orders?f_status=paid",
    Value: func(ctx context.Context) (string, error) {
        n, err := db.Table("orders").Where("status", "=", "paid").Count(ctx)
        return strconv.FormatInt(n, 10), err
    },
})
```

`Value` returns the figure as it is shown, formatted by the application
(`"12"`, `"1 234,00 kr"`): the panel does not know a count from an amount.
A catalogue translates the label under `admin.metric.<name>`.

### Who sees a card

A card is shown to whoever may take its `Action` (default `ActionList`) on
its `Resource`, with no record, and may read each column in `Fields`, the
same field permission the list asks. Anybody else sees nothing of it, not an
empty card, and its `Value` is not called for them. `Resource` is required:
a figure about the orders is the orders' data. Name in `Fields` the columns
the figure is made of: a sum of the totals is the totals, and somebody who
may not read a total may not read their sum.

For a figure only some may see, give the card an action of its own and grant
it to them:

```go
admin.Metric{Name: "revenue", Resource: "orders", Action: "revenue", ...}
```

`RoleAuthorizer` refuses an action its map does not have, so add it there;
a policy gets it as the ability `"revenue"`. An `AuthorizerFunc` that
refuses some actions and allows the rest grants it, so refuse it there by
name.

### The cache, and what a Value may not do

**A `Value` must not depend on who is asking.** Requests that come while a
card is being computed share that one call, and with `CacheFor` the value is
kept by `Name` and given to every request until it runs out, whoever sent
it. Who sees the card is asked on every request, the cached ones too: the
cache keeps values, not decisions. A figure that is different for each
person ("my open tickets") belongs on a [custom page](#custom-pages).

The `ctx` a `Value` gets is not the request's, nor made from it: it ends
after `Timeout` and carries no request values at all, no value a middleware
put there and no `authz` actor (`authz.ActorFrom` finds none). Whatever a
`Value` read of the first request would be shown to every request after it,
organization B given organization A's figure; so it cannot, and one that
looks for an actor fails, and its card is unavailable. The first request
going away does not cancel the call the others wait on either. Per-person
and per-organization figures belong on a [custom page](#custom-pages),
which gets the request. Only successes are kept: a failure is asked again on
the next visit. The cache is measured on the panel's clock.

### Slow and failing cards

Each card is computed in a goroutine of its own, under its own `Timeout`
(default 2 seconds). The page waits for the slowest, so at most the longest
`Timeout`, and returns sooner if the request goes away. A card whose
`Value` returns an error, panics, or has not answered in time shows
"Unavailable" (`admin.metric_unavailable`), and the reason is logged with
`slog.Error`, with the card's name: an error's text is never on the page,
where it would tell whoever reads it the schema. The other cards are not
affected.

A `Value` that ignores its context cannot be stopped. The page does not wait
for it past its `Timeout`, and it is not called again until it returns: its
card is unavailable meanwhile (logged once for that call), so a query that
hangs is one goroutine, not one for every visit. A `Value` that ends its
goroutine with `runtime.Goexit` (a test helper's `t.FailNow`) is a failed
call like any other.

### Links

`Link` is `"r/<resource>"`, with filters (`f_<column>=`) and a `sort` if
it has them, or `"p/<page>"` with no query. The panel builds the URL again under its mount from the
resource or page it names, so a card cannot lead out of the panel; anything
else (`https://`, `//`, `/r/...`, a path below the resource, a fragment) is
an error from `Err`. So is a list query the list would not honour: a
filter the resource does not have, a bound on a filter that is not a range,
a value the filter drops (`f_status=nope`), a sort by a column it does not
list; and any other parameter: a card's link is the list filtered to what
the card counts, not a search (`q` reaches different columns for different
people), a direction or a page. A card that says 4 and links to a list of
40 is worse than no link.

The link is shown only to whoever may follow it: list the resource, use each
filter in it and read the sort column (a filter somebody may not use is
dropped from their list, which would then not be what the card counts), or
open the page. The card is still shown without it.

### What `Err` reports

`AddMetric` checks a card on its own: a name of `a-z`, `0-9` and `_`, two
cards of one name, no `Resource`, no `Value`, a negative `Timeout` or
`CacheFor`, and a `Link` that is not one. What it names is checked by `Err`,
so a card may be added before its resource or page is registered: a
resource the panel does not have, a column in `Fields` it does not show, and
the link's resource, page and filters. A panel with any of them does not
serve.

The cards are laid out by the `.metrics` grid in the panel's stylesheet,
with nothing inline, so the dashboard keeps to the production CSP.

## Custom pages

Half the value of an admin panel is that it becomes where internal tooling
lives.

```go
panel.AddPage(admin.Page{
    Path:  "reports",
    Title: "Reports",
    Body: func(ctx admin.Context) (admin.Content, error) {
        return admin.Content(renderReport()), nil
    },
    Post: func(ctx admin.Context) (string, error) {
        return "", regenerate(ctx, ctx.Request.Form.Get("month"))
    },
})
```

`Body` returns HTML the panel wraps in its own chrome. `Content` is inserted
without escaping, so a page rendering user input must escape it.

A page with its own POST form renders the token with `admin.CSRFField(ctx)`,
which is empty when the panel has no `CSRFToken`:

```go
Body: func(ctx admin.Context) (admin.Content, error) {
    return `<form method="POST">` + admin.CSRFField(ctx) +
        `<button name="month" value="2026-12">Regenerate</button></form>`, nil
},
```

## Under the production CSP

With `DEBUG=false` the framework sends `script-src 'self'; style-src 'self'`,
which refuses inline `<style>`, `<script>`, `style=` and `onclick=`. The panel
uses none of them, so it needs no CSP exception. Its stylesheet and script are
embedded and served by the panel itself, at `{mount}/_static/panel.css` and
`{mount}/_static/panel.js`:

- Behind the panel's authorizer: an anonymous visitor gets 404, so the files
  do not give away where the panel is. Any known account gets them, even one
  that may open a single edit screen and no list, because every screen links
  them.
- `X-Content-Type-Options: nosniff`, and cached privately. The screens link
  them with a hash of the file in the URL, which is cached for a year; any
  other URL is revalidated.

A custom page and the ops dashboard are held to the same policy. Style them
with the panel's classes (`card`, `btn`, `empty`, `nowrap`, `subhead`,
`form.inline` and the rest of `admin/static/panel.css`), and ask before a
form is sent with `data-confirm`, which the panel's script handles on every
screen:

```html
<form method="POST" data-confirm="Regenerate the report?">...</form>
<button type="submit" name="action" value="purge" data-confirm="Purge it?">Purge</button>
```

On a button the question is that button's; on a form it is asked whatever
submits it, including the Enter key. The script is loaded without `defer`,
so the questions are in place before anything on the page can be clicked.

## The ops dashboard

```go
import "github.com/jimmitjoo/tjo/ops"

tracing := otel.NewModule()
app, err := tjo.New(rootPath, tjo.WithModules(tracing))
if err != nil {
    return err
}

recorder := ops.NewRecorder(0)
if tracing.Provider != nil {
    if tp := tracing.Provider.TracerProvider(); tp != nil {
        tp.RegisterSpanProcessor(recorder)
    }
}

panel.AddPage(ops.Pages(ops.Config{
    Recorder:  recorder,
    Queues:    []*jobs.SQLQueue{queue},
    Workflows: workflows,
    Health:    database.NewHealthChecker(app.Data.DB.Pool, 2*time.Second),
    Cron: ops.CronFunc(func() []ops.CronRun {
        runs := app.Background.CronStatus()
        out := make([]ops.CronRun, 0, len(runs))
        for _, r := range runs {
            out = append(out, ops.CronRun(r))
        }
        return out
    }),
})...)
```

Panels: grouped errors, slowest requests, slowest queries, queue depth and age,
failed jobs with a retry and a discard, workflows that stopped and which step
they stopped on, cron last-run, and database health.

Reading the page is `ActionList`; pressing its buttons is `ActionUpdate`, so an
operator who may look at the queue but not retry jobs is expressible without
configuring anything here.

### The profiler

```go
ops.Config{
    // ...
    Profiler: true,
}
```

Adds a second page and links the dashboard to it. An authorized operator then
runs

```bash
go tool pprof http://host/_admin/p/pprof/heap
```

and everybody else gets a 404 — not a 403, which would confirm to somebody
guessing that the path is a profiler.

**It needs `admin.ActionProfile`, which is not in `admin.DefaultPermissions`.**
A heap dump is whatever was in memory: session identifiers, tokens, request
bodies, decrypted secrets. Somebody who may read the ops dashboard should not
thereby be able to download the process. `RoleAuthorizer` refuses actions its
map does not mention, so granting it is something somebody wrote down:

```go
permissions := admin.DefaultPermissions()
permissions[admin.ActionProfile] = auth.PermManageOrg
```

Turning `Profiler` on and granting the action to nobody gives a page that
refuses everyone, which is the safe way round.

**Nothing is registered on `http.DefaultServeMux`.** `import _ "net/http/pprof"`
publishes `/debug/pprof/` there as a side effect of the import, so anything else
in the binary that serves the default mux starts serving heap dumps to whoever
can reach it. This package writes its handlers over `runtime/pprof` and
`runtime/trace` instead, and there is a test asserting the default mux is
untouched — because the failure mode of getting it wrong is silent and total.
Since v0.24.0 nothing an application always links imports `net/http/pprof`
either: tjo's routers give request IDs and record response statuses
themselves, without `github.com/go-chi/chi/v5/middleware` (#596). That package
imports `net/http/pprof` for its `Profiler`, so an application that imports it
for `middleware.RequestID` or `middleware.Logger` has `/debug/pprof/` on the
default mux again. Serve the default mux from nowhere, or leave that package
out.

`?seconds=` on `profile` and `trace` is capped at `ops.MaxProfileSeconds` (120).
An unbounded one holds a profiling session open for as long as the caller likes,
and no second profile can start while it runs.

There is no continuous profiling, no stored history and no flame graphs.
`go tool pprof` reads the endpoint; that is the interface.

### What the recorder is

Everything else on the page is read from rows or from process state. Errors,
slow requests and slow queries are not: the framework *emits* those as spans and
exports them, and nothing keeps them. `ops.Recorder` is a bounded ring buffer
registered on the span pipeline that already exists — no new service, no second
instrumentation, and a fixed memory cost. The page says how big the window is
rather than implying it has seen everything.

An empty panel says why it is empty. "No slow queries" and "the database is not
instrumented" look identical and mean opposite things; if no database spans have
been recorded at all, the panel names `otel.WrapDB`.
