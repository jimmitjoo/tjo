- **An admin filter past an INT column's range is a 500 on PostgreSQL no
  more (#305).** `?f_views=3000000000` was bound as the column's type, int4,
  which cannot hold it. A whole number is now bound as a bigint
  (`views = $1::bigint`): the parameter is cast, never the column, so the
  column's index is still used, and the list shows what the comparison
  means (no row equal or above, every row below), as on MySQL, MariaDB and
  SQLite.
