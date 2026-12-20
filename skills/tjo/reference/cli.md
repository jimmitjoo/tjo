# The tjo CLI

```
tjo new <name> [-t default|blog|api|saas|shop|inertia] [-d postgres|mysql|mariadb|sqlite]
tjo make handler <Name>
tjo make controller <Name>          # resource controller
tjo make api-controller <Name>
tjo make model <Name>
tjo make columns [table]            # regenerate data/*_columns.go from live DB
tjo make migration <name>
tjo make auth                       # users, tokens, login, 2FA, remember-me, views, routes
tjo make session                    # session table migration (postgres, mysql, mariadb; not sqlite)
tjo make mail <name>
tjo make middleware <Name>
tjo migrate up|down|reset [n|all]
tjo run                             # build and run (add -w / --watch for live reload)
tjo deploy                          # build and deploy the application binary
tjo mcp                             # Model Context Protocol server over stdio
tjo doctor                          # static checks on validate tags and generated files
tjo upgrade [--to <ver>] [--dry-run] # guided upgrade of framework, CLI and mechanical rewrites
tjo version
```

## Notes that matter

- `tjo new` extracts the project skeleton embedded directly in the CLI binary
  via `go:embed` (no git clone or network access required to scaffold).
- `tjo make auth` writes the migration, the models, the middleware, the
  handlers, the views **and the routes**. If it cannot find its insertion point
  in `routes.go` it fails loudly rather than reporting success -- it used to
  match a marker that no longer existed and wrote no routes at all.
- `tjo mcp` exposes the generators over MCP. Tool names are namespaced `tjo_*`
  and the list order is stable, so a client can cache it and diff it.
