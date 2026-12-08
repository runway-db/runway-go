// Package sqlite is the runway Driver for SQLite, over any database/sql
// SQLite driver (modernc.org/sqlite, github.com/mattn/go-sqlite3, …).
//
//	db, _ := sql.Open("sqlite", "app.db")
//	conn, _ := db.Conn(ctx) // one dedicated connection per run
//	defer conn.Close()
//	m := runway.New(sqlite.New(conn), runway.Options{})
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	runway "github.com/runway-db/runway-go"
	"github.com/runway-db/runway-go/csvload"
)

// Driver runs everything over one *sql.Conn.
type Driver struct {
	runway.ANSIQuoter
	conn *sql.Conn
}

var _ runway.Driver = (*Driver)(nil)

// New wraps a dedicated connection. Don't use a *sql.DB: scripts open and
// commit their own transactions, which needs every statement on one connection.
func New(conn *sql.Conn) *Driver { return &Driver{conn: conn} }

func (d *Driver) Engine() string { return runway.EngineSQLite }

func (d *Driver) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := d.conn.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (d *Driver) Query(ctx context.Context, query string, args ...any) (runway.Rows, error) {
	rows, err := d.conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return sqlRows{rows}, nil
}

type sqlRows struct{ *sql.Rows }

func (r sqlRows) Close() { _ = r.Rows.Close() }

func (d *Driver) ExecScript(ctx context.Context, sql string) error {
	_, err := d.conn.ExecContext(ctx, sql)
	return err
}

const schema = `CREATE TABLE IF NOT EXISTS _runway_history (
    id                 INTEGER PRIMARY KEY,
    package            TEXT    NOT NULL,
    name               TEXT    NOT NULL,
    revision           INTEGER NOT NULL,
    type               TEXT    NOT NULL CHECK (type IN ('change', 'plan')),
    hash               TEXT    NOT NULL,
    revert_hash        TEXT    NULL,
    status             TEXT    NOT NULL CHECK (status IN ('pending', 'running', 'success', 'failed')),
    created_at         TEXT    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at         TEXT    NULL,
    finished_at        TEXT    NULL,
    execution_time_ms  INTEGER NULL,
    reverted_at        TEXT    NULL,
    error              TEXT    NULL,
    runner             TEXT    NOT NULL,
    baseline           INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS _runway_history_entry ON _runway_history (package, name, revision);
CREATE TABLE IF NOT EXISTS _runway_lock (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    token         TEXT    NOT NULL,
    owner_host    TEXT    NOT NULL,
    owner_pid     INTEGER NOT NULL,
    runner        TEXT    NOT NULL,
    acquired_at   TEXT    NOT NULL,
    heartbeat_at  TEXT    NOT NULL
)`

// BusyTimeout is set on the connection by CreateTables if it has none, so
// concurrent runners wait for each other's writes instead of failing.
const BusyTimeout = 5 * time.Second

func (d *Driver) CreateTables(ctx context.Context, _ func(string)) error {
	var busy int64
	if err := d.conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil {
		return err
	}
	if busy == 0 {
		if _, err := d.conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", BusyTimeout.Milliseconds())); err != nil {
			return err
		}
	}
	// One statement at a time: not every driver accepts several per Exec.
	for _, stmt := range strings.Split(schema, ";\n") {
		if _, err := d.conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (d *Driver) IsLockConflict(err error) bool {
	if err == nil {
		return false
	}
	// Driver-agnostic: match SQLite's own messages.
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "constraint failed: _runway_lock") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "SQLITE_BUSY")
}

func (d *Driver) TrySessionLock(context.Context) (bool, bool, error) { return false, false, nil }
func (d *Driver) ReleaseSessionLock(context.Context) error           { return nil }

// InTransaction probes with BEGIN: it fails inside a transaction, and is
// rolled back straight away otherwise.
func (d *Driver) InTransaction(ctx context.Context) (bool, error) {
	if _, err := d.conn.ExecContext(ctx, "BEGIN"); err != nil {
		if strings.Contains(err.Error(), "within a transaction") {
			return true, nil
		}
		return false, err
	}
	_, err := d.conn.ExecContext(ctx, "ROLLBACK")
	return false, err
}

// Copy parses the CSV and inserts it with one prepared statement. If no
// transaction is open, it wraps this step alone in BEGIN/COMMIT: otherwise
// every row would commit on its own, which is very slow on SQLite.
func (d *Driver) Copy(ctx context.Context, spec *runway.CopySpec, data io.Reader) (err error) {
	inTx, err := d.InTransaction(ctx)
	if err != nil {
		return err
	}
	if !inTx {
		if _, err := d.conn.ExecContext(ctx, "BEGIN"); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				_, _ = d.conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
				return
			}
			_, err = d.conn.ExecContext(ctx, "COMMIT")
		}()
	}
	return InsertCSV(ctx, d.conn, spec, data)
}

// Preparer is satisfied by *sql.Conn, *sql.DB and *sql.Tx.
type Preparer interface {
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
}

// InsertCSV loads CSV rows with one prepared INSERT using '?' placeholders,
// reused for every row. Values are passed as text, or nil for NULL. Errors
// name the file and the physical line (the header is line 1), as
// "<file> line N: …", the same as the Rust client.
func InsertCSV(ctx context.Context, p Preparer, spec *runway.CopySpec, data io.Reader) error {
	ph := strings.TrimSuffix(strings.Repeat("?, ", len(spec.Columns)), ", ")
	stmt, err := p.PrepareContext(ctx, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", spec.Table, strings.Join(spec.Columns, ", "), ph))
	if err != nil {
		return err
	}
	defer stmt.Close()
	r := csvload.NewReader(data, spec.DelimiterRune(), spec.QuoteRune())
	null := spec.NullString()
	for n := 1; ; n++ {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		var perr *csvload.ParseError
		if errors.As(err, &perr) {
			return fmt.Errorf("%s line %d: %w", spec.File, perr.Line, perr.Err)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", spec.File, err)
		}
		if n == 1 && spec.Header {
			continue
		}
		if len(rec) != len(spec.Columns) {
			return fmt.Errorf("%s line %d: %d fields, but %d columns", spec.File, r.Line(), len(rec), len(spec.Columns))
		}
		if _, err := stmt.ExecContext(ctx, csvload.Values(rec, null)...); err != nil {
			return fmt.Errorf("%s line %d: %w", spec.File, r.Line(), err)
		}
	}
}

// SetStatementTimeout does nothing: SQLite has no statement timeout.
func (d *Driver) SetStatementTimeout(context.Context, time.Duration) (func(context.Context) error, error) {
	return func(context.Context) error { return nil }, nil
}

func (d *Driver) LockOwner(ctx context.Context) (*runway.LockOwner, error) {
	var (
		o   runway.LockOwner
		age int64
	)
	err := d.conn.QueryRowContext(ctx, `SELECT owner_host, owner_pid, runner, acquired_at,
  CAST(strftime('%s', 'now') AS INTEGER) - CAST(strftime('%s', heartbeat_at) AS INTEGER)
FROM _runway_lock WHERE id = 1`).Scan(&o.Host, &o.PID, &o.Runner, &o.AcquiredAt, &age)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.HeartbeatAge = time.Duration(age) * time.Second
	return &o, nil
}

// Tables lists every table but SQLite's own (sqlite_*) and Runway's.
func (d *Driver) Tables(ctx context.Context) ([]string, error) {
	return queryStrings(ctx, d.conn, `SELECT name FROM sqlite_master
WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT IN ('_runway_history', '_runway_lock')
ORDER BY name`)
}

func queryStrings(ctx context.Context, conn *sql.Conn, q string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
