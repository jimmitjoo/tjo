# Tjo Skeleton

![Tjo Logo](public/images/tjo-logo.svg)

Minimal starting point for Tjo applications.

## Quick Start

```bash
# Create project
tjo new myapp
cd myapp

# Configure - tjo new already wrote .env with a generated KEY.
# Edit it with your database settings. Do NOT overwrite it with
# .env.example, which ships an empty KEY.
$EDITOR .env

# Run
tjo run
```

Open [http://localhost:4000](http://localhost:4000)

## Adding Features

```bash
tjo make auth                    # Authentication system
tjo make model Post              # Data model
tjo make handler Blog            # HTTP handler
tjo make migration create_posts  # Database migration
tjo make middleware ratelimit    # Middleware
tjo make mail welcome            # Email template
```

## Project Structure

```
myapp/
├── main.go              # Entry point
├── bootstrap.go         # Framework init
├── routes.go            # Routes
├── handlers/            # HTTP handlers
├── data/                # Models
├── middleware/          # Middleware
├── views/               # html/template views, compiled into the binary
├── public/              # Static assets
├── migrations/          # DB migrations, compiled into the binary
├── .env.example         # Config template
└── docker-compose.yml   # Dev services
```

## Configuration

Copy `.env.example` to `.env`:

| Variable | Description | Example |
|----------|-------------|---------|
| `APP_NAME` | Application name | `myapp` |
| `PORT` | Server port | `4000` |
| `DATABASE_TYPE` | Database driver | `postgres`, `mysql` |
| `DATABASE_HOST` | Database host | `localhost` |
| `DATABASE_PORT` | Database port | `5432` |
| `DATABASE_NAME` | Database name | `myapp` |
| `DATABASE_USER` | Database user | `postgres` |
| `DATABASE_PASS` | Database password | `secret` |

## Development

### Hot Reload

```bash
tjo run -w
# or
air
```

### Docker Services

```bash
docker-compose up -d    # PostgreSQL, Redis, MinIO
```

### Tailwind CSS

The CSS is built with Tailwind's standalone binary, so no Node is needed.
Install the version tjo pins once; it is checked against its SHA-256 and kept
in `./bin`, which git ignores:

```bash
tjo tailwind install
```

`tjo run` then builds `public/css/styles.css` before it starts the app, and
`tjo run -w` keeps Tailwind watching beside it. `tjo tailwind build [--watch]`
builds it on its own.

To use npm plugins instead, run `npm install`: with `./node_modules` present
and no `./bin/tailwindcss` or `tailwindcss` on your `PATH`, tjo builds through
`npm run build` and `npm run watch`.

### Working against a local framework checkout

Use a `go.work` (gitignored), never a `replace` in `go.mod`, because that breaks
the build for everyone who does not have the framework as a sibling directory:

```bash
go work init . ../tjo
```

## Documentation

- [Tjo Framework](https://github.com/jimmitjoo/tjo)
- [Go html/template](https://pkg.go.dev/html/template)
- [Chi Router](https://github.com/go-chi/chi)

## License

MIT
