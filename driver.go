package runway

import (
	"context"
	"io"
	"time"
)

// Engine identifiers, as used in package.json and engine directory names.
const (
	EnginePostgres = "postgres"
	EngineSQLite   = "sqlite"
	EngineMySQL    = "mysql"
	EngineMSSQL    = "mssql"
)

// Driver is one dedicated database connection, wrapped for a specific engine.
// Every statement of a run goes through it, in order. It's implemented by the
// postgres and sqlite subpackages; implement it yourself to add an engine.
//
// Queries passed to Exec and Query by the migrator use '?' placeholders and
// unqualified table names (_runway_history, _runway_lock); drivers must
// rewrite them for their placeholder style and wherever they keep the tables. Script
// steps are never passed through Exec with arguments, so they're never
// rewritten: use ExecScript for those.
type Driver interface {
	// Engine returns the engine identifier, e.g. "postgres".
	Engine() string

	// Exec runs a statement with '?' placeholders and returns rows affected.
	Exec(ctx context.Context, query string, args ...any) (int64, error)
	// Query runs a query with '?' placeholders.
	Query(ctx context.Context, query string, args ...any) (Rows, error)
	// ExecScript runs one script step's SQL exactly as written, with no
	// parameters (Postgres: the simple query protocol).
	ExecScript(ctx context.Context, sql string) error
	// Quoter quotes run-time variable values for this engine.
	Quoter

	// Tables lists the database's tables, sorted, other than Runway's own:
	// on SQLite every table but sqlite_* ones; on Postgres every table in a
	// schema on the search path. Apply uses it to refuse a database with
	// tables but no history (UntrackedDatabase).
	Tables(ctx context.Context) ([]string, error)

	// CreateTables creates _runway_history and _runway_lock if needed. warn
	// reports a non-fatal problem (it ends up in Result.Warnings).
	CreateTables(ctx context.Context, warn func(string)) error
	// IsLockConflict reports whether err, from inserting the lock row, means
	// someone else holds it: a unique or primary-key violation, or (SQLite)
	// a busy database.
	IsLockConflict(err error) bool

	// TrySessionLock tries once to take the engine's session lock. Engines
	// without session locks return supported=false.
	TrySessionLock(ctx context.Context) (supported, acquired bool, err error)
	// ReleaseSessionLock releases the session lock, if supported.
	ReleaseSessionLock(ctx context.Context) error

	// InTransaction reports whether the connection is inside a transaction.
	InTransaction(ctx context.Context) (bool, error)
	// Copy bulk-loads CSV data into a table, inside whatever transaction is open.
	Copy(ctx context.Context, spec *CopySpec, data io.Reader) error

	// SetStatementTimeout bounds every following statement (and lock wait)
	// to d. restore puts back the values in force before the call (not the
	// server defaults: the application may have set its own). Engines
	// without such a setting return a restore that does nothing.
	SetStatementTimeout(ctx context.Context, d time.Duration) (restore func(context.Context) error, err error)

	// LockOwner reads the _runway_lock row, with the heartbeat's age measured
	// by the database's clock. It returns nil if there is no row.
	LockOwner(ctx context.Context) (*LockOwner, error)
}

// Rows is a minimal result set.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}
