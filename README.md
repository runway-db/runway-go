# runway-go

Run [Runway](https://github.com/runway-db/runway) migrations from your Go application.

Runway is a database migration tool where changes declare what they depend on, instead of being numbered in one long sequence. You write and organize migrations with the `runway` CLI, then build them into a **package**: a directory or ZIP file that already contains everything needed to deploy, with the order resolved, SQL split into statements and hashes computed. This library takes that package and applies it to your database, so your service can migrate itself at startup, in a deploy job or in tests, with no CLI on the server.

runway-go never parses SQL or works out the order itself. That all happens once, in `runway package`, so the Go and Rust clients (and any others) behave identically. They run the same shared conformance suite to keep it that way.

**Databases:** PostgreSQL (via [pgx](https://github.com/jackc/pgx)) and SQLite (any `database/sql` driver).

## Install

```sh
go get github.com/runway-db/runway-go
```

Requires Go 1.26 or later.

## Quick start

Build your Runway project into a package next to your Go code, and embed it. With `go:generate`, `go generate ./...` rebuilds the package whenever the migrations change:

```go
//go:generate runway package -p ../../db --exploded -o migrations
//go:embed all:migrations
var migrations embed.FS
```

`go generate` runs in the directory of the file containing the directive, so `-p` is the Runway project relative to that file (here `db/` at the repository root, for a file in `cmd/server/`). `--exploded` writes a directory rather than a ZIP file, so changes to the package show up as readable diffs in review. Add `--release` for production builds: every change must then be in a locked plan.

To catch a package that wasn't rebuilt after a migration changed, run the same command with `--check` in CI: it writes nothing, and fails if the package is out of date.

Apply it at startup, over one dedicated connection (not a pool: migration scripts open and commit their own transactions):

```go
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"os"

	"github.com/jackc/pgx/v5"
	runway "github.com/runway-db/runway-go"
	"github.com/runway-db/runway-go/postgres"
)

//go:generate runway package -p ../../db --exploded -o migrations
//go:embed all:migrations
var migrations embed.FS

func main() {
	ctx := context.Background()

	sub, _ := fs.Sub(migrations, "migrations")
	pkg, err := runway.Load(sub)
	if err != nil {
		log.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close(ctx)

	m := runway.New(postgres.New(conn), runway.Options{})
	res, err := m.Apply(ctx, []*runway.Package{pkg})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("applied %d entries", len(res.Applied))
}
```

`Load` takes any `fs.FS`, so a package can also come from disk (`os.DirFS`) or a ZIP file (`zip.Reader`).

For SQLite, check a single connection out of the pool:

```go
db, _ := sql.Open("sqlite", "app.db")
conn, _ := db.Conn(ctx)
defer conn.Close()

m := runway.New(sqlite.New(conn), runway.Options{})
```

With a `pgxpool.Pool`, acquire a connection and pass `poolConn.Conn()`. With `database/sql` and the pgx stdlib driver, use `postgres.FromStdlib`.

## What it does

- **Applies packages and their dependencies.** Pass every package in one list. Dependencies run first, and each package's changes run in the order `runway package` worked out.
- **Takes a lock**, so two instances starting at once don't both migrate. A second one waits (up to `LockTimeout`), then fails with `ErrLockHeld`, naming the holder.
- **Records history** in `_runway_history`, which `runway status` reads too.
- **Refuses to run on a mismatch.** If an applied change was edited since (`ErrHashMismatch`), if the database has changes the package doesn't (`ErrDatabaseAhead`), or if a run was interrupted (`ErrResolveRequired`), nothing runs. You see why before anything is touched.
- **Refuses a database it doesn't know.** If there's no history but the database already has tables, it was probably migrated by another tool: applying would run every change again. Apply stops with `ErrUntrackedDatabase`, naming some of the tables. Use `Baseline` for such a database, or set `AllowExistingTables`.
- **Verifies.** Each change's verify script runs right after its deploy. If it fails, the change is reverted (with its revert script) and recorded as failed, so the next run deploys it again from scratch. If it can't be reverted, the run stops with `ErrUnverifiedDeploy` and later runs refuse to start until someone checks the database and runs `runway resolve`. After the run, the verify scripts of the newest changes run again, to catch one change breaking another.

## Operations

| Method | Does |
|---|---|
| `Apply(ctx, pkgs)` | Applies everything pending. |
| `ApplyTo(ctx, pkgs, target)` | Applies up to and including one change or plan. |
| `Revert(ctx, pkgs, name)` | Reverts every applied change of one package, newest first. |
| `RevertTo(ctx, pkgs, name, entry)` | Reverts everything applied after `entry`. |
| `Baseline(ctx, pkgs, target)` | Marks changes as applied without running them, for a database another tool already brought up to date. |
| `History(ctx)` | Returns the history rows. |

Targets name a change or a plan of a package:

```go
m.ApplyTo(ctx, pkgs, runway.Target{Package: "billing", Entry: runway.Plan("v1.2")})
m.ApplyTo(ctx, pkgs, runway.Target{Package: "billing", Entry: runway.Change("add_invoices", 0)}) // 0: the newest revision
```

## Options

```go
runway.Options{
	LockTimeout:         2 * time.Minute,                // default 5 minutes
	DevPackagePolicy:    runway.DevPackageRefuse,        // see below; default DevPackageWarn
	VerifyFailurePolicy: runway.VerifyError,             // fail the run if re-verifying fails; default VerifyWarn
	Vars:                map[string]string{"app_role": "billing_rw"},
	Logger:              slog.Default(),                 // warnings and progress
}
```

| Option | Default | Meaning |
|---|---|---|
| `LockTimeout` | 5 minutes | How long to wait for another run's lock. |
| `DevPackagePolicy` | `DevPackageWarn` | What to do with a development build (one built without `--release`) on a database that already has a released plan: `DevPackageWarn`, `DevPackageRefuse`, or `DevPackageAllow`. |
| `VerifyFailurePolicy` | `VerifyWarn` | Re-verifying after a run only warns by default (the changes stay applied). `VerifyError` returns `ErrVerifyFailed`. |
| `Vars` | none | Values for run-time variables (see below). |
| `AllowExistingTables` | `false` | Apply even though history is empty and the database already has tables. |
| `SkipBaselineVerify` | `false` | `Baseline` verifies the database before recording anything, unless set. |
| `VerifyStatementTimeout` | 30 seconds | On Postgres, `statement_timeout` and `lock_timeout` while re-verifying. |
| `Runner` | `runway-go/<version>` | Recorded in history and in the lock. |
| `Logger` | `slog.Default()` | Receives warnings and progress. Warnings are also returned in `Result.Warnings`. |

## Run-time variables

Scripts can use psql-style variables, declared in the Runway project with optional defaults:

```sql
GRANT SELECT ON invoices TO :"app_role";   -- an identifier
COMMENT ON TABLE invoices IS :'label';      -- a string literal
```

Pass raw values; they're quoted for the database:

```go
runway.Options{Vars: map[string]string{"app_role": "billing_rw", "label": "it's billing"}}
```

A variable with neither a value nor a default fails with `ErrMissingVariable` before anything runs.

## Errors

Every error the library defines has a sentinel for `errors.Is` and a type with details for `errors.As`:

```go
_, err := m.Apply(ctx, pkgs)

var held *runway.LockHeldError
switch {
case errors.As(err, &held) && held.Owner != nil:
	log.Printf("another deploy (%s, pid %d) is migrating", held.Owner.Host, held.Owner.PID)
case errors.Is(err, runway.ErrHashMismatch):
	log.Print("an applied migration was edited; see the error for which one")
}
```

The names match the Runway client guide (`HashMismatch` → `ErrHashMismatch`), so errors read the same from every client.

## PostgreSQL

Runway keeps its tables in their own schema, `runway` by default. Roles you grant access to your application's schemas then can't write Runway's history or take its lock. Both are configurable:

```go
postgres.New(conn,
	postgres.HistorySchema("deploy_history"), // default "runway"
	postgres.RestrictHistory(),               // on every run, revoke everyone else's privileges on Runway's tables
)
```

The lock is a session advisory lock, held for the whole database. Deployments into different history schemas of one database therefore take turns.

**Avoid a deploy role named like the history schema** (e.g. a role named `runway`). With Postgres's default `search_path` (`"$user", public`), tables your migrations create without a schema would land in the history schema too. runway-go warns about this. If you later switch to another history schema, runs refuse to start, because they find the existing history through `$user`. Fix it with `ALTER ROLE runway SET search_path = public`, or move the history with the `ALTER TABLE … SET SCHEMA` commands the error gives.

## SQLite

The lock is a row in `_runway_lock`. If the connection has no busy timeout, runway-go sets one of 5 seconds. Copy steps (bulk loads from CSV) run as prepared `INSERT`s, inside the script's transaction if it has one.

## Development

```sh
mise run test    # all tests; Postgres tests start a postgres:18 container
mise run lint    # gofmt and go vet
```

The Postgres tests need Docker or Podman, or an existing server whose user may create databases: `RUNWAY_TEST_POSTGRES_URL=postgres://user:pass@host/db`. Without either they're skipped, with the reason. `RUNWAY_TEST_REQUIRE_POSTGRES=1` (set in CI) makes that a failure instead.

`testdata/cases` is a copy of Runway's shared conformance suite. Change cases in the Runway repository, then run `mise run conformance:sync` (see [`testdata/README.md`](testdata/README.md)).

| Package | Contents |
|---|---|
| `runway` | Loading, validation, locking, apply, revert, baseline. No database dependencies. |
| `postgres` | Driver over pgx. |
| `sqlite` | Driver over `database/sql`. |
| `csvload` | CSV reader that tells quoted from unquoted fields, for loading copy steps on SQLite. |

## License

Licensed under either of [Apache License, Version 2.0](LICENSE-APACHE) or [MIT license](LICENSE-MIT), at your option.
