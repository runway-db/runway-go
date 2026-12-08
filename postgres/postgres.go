// Package postgres is the runway Driver for PostgreSQL, over pgx.
//
//	conn, _ := pgx.Connect(ctx, url) // one dedicated connection per run
//	defer conn.Close(ctx)
//	m := runway.New(postgres.New(conn), runway.Options{})
//
// From a pgxpool.Pool, acquire a connection and pass poolConn.Conn(); from
// database/sql with the pgx stdlib driver, use FromStdlib.
//
// Runway's tables live in their own schema, "runway" by default (see
// HistorySchema), so roles granted access to the application's schemas can't
// write Runway's history or take its lock.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	runway "github.com/runway-db/runway-go"
)

// AdvisoryLockKey is the session lock key: "RUNWAY" in ASCII.
const AdvisoryLockKey int64 = 0x52554E5741590000

// DefaultHistorySchema is the schema holding Runway's tables unless
// HistorySchema says otherwise.
const DefaultHistorySchema = "runway"

// Driver runs everything over one *pgx.Conn.
type Driver struct {
	runway.ANSIQuoter
	conn     *pgx.Conn
	schema   string
	restrict bool
	warned   bool
}

var _ runway.Driver = (*Driver)(nil)

// Option configures a Driver.
type Option func(*Driver)

// HistorySchema keeps _runway_history and _runway_lock in schema (default
// "runway"). Deploying one package into several schemas of a database takes
// a history schema per deployment: deployments sharing one share a history.
func HistorySchema(schema string) Option { return func(d *Driver) { d.schema = schema } }

// RestrictHistory revokes, on every run, all privileges on Runway's tables
// and their id sequence from everyone but their owner, PUBLIC included.
func RestrictHistory() Option { return func(d *Driver) { d.restrict = true } }

// New wraps a dedicated pgx connection.
func New(conn *pgx.Conn, opts ...Option) *Driver {
	d := &Driver{conn: conn, schema: DefaultHistorySchema}
	for _, o := range opts {
		o(d)
	}
	return d
}

// Schema returns the history schema.
func (d *Driver) Schema() string { return d.schema }

// FromStdlib runs fn with a Driver for a database/sql connection opened with
// the pgx stdlib driver ("pgx"). The connection must stay checked out (a
// *sql.Conn) for the whole run.
func FromStdlib(conn *sql.Conn, fn func(*Driver) error, opts ...Option) error {
	var inner error
	err := conn.Raw(func(dc any) error {
		c, ok := dc.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("postgres: connection is %T, not a pgx stdlib connection", dc)
		}
		inner = fn(New(c.Conn(), opts...))
		return nil
	})
	return errors.Join(err, inner)
}

func (d *Driver) Engine() string { return runway.EnginePostgres }

// rebind turns '?' placeholders into $1, $2, …. Only used for the
// migrator's own statements, which never contain '?' otherwise.
func rebind(q string) string {
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// historyTable matches Runway's table names (not _runway_history_id_seq).
var historyTable = regexp.MustCompile(`\b_runway_(history|lock)\b`)

// qualify puts the history schema in front of Runway's table names in the
// migrator's own statements. Script steps are never qualified.
func (d *Driver) qualify(q string) string {
	return historyTable.ReplaceAllString(q, pgx.Identifier{d.schema}.Sanitize()+".$0")
}

// Exec runs one of the migrator's statements, with '?' placeholders and
// unqualified table names.
func (d *Driver) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	tag, err := d.conn.Exec(ctx, rebind(d.qualify(query)), args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// Query runs one of the migrator's queries, like Exec.
func (d *Driver) Query(ctx context.Context, query string, args ...any) (runway.Rows, error) {
	rows, err := d.conn.Query(ctx, rebind(d.qualify(query)), args...)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// ExecScript sends the step over the simple query protocol, exactly as written.
func (d *Driver) ExecScript(ctx context.Context, sql string) error {
	return d.conn.PgConn().Exec(ctx, sql).Close()
}

const schema = `CREATE TABLE IF NOT EXISTS _runway_history (
    id                 BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    package            TEXT        NOT NULL,
    name               TEXT        NOT NULL,
    revision           INTEGER     NOT NULL,
    type               TEXT        NOT NULL CHECK (type IN ('change', 'plan')),
    hash               TEXT        NOT NULL,
    revert_hash        TEXT        NULL,
    status             TEXT        NOT NULL CHECK (status IN ('pending', 'running', 'success', 'failed')),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at         TIMESTAMPTZ NULL,
    finished_at        TIMESTAMPTZ NULL,
    execution_time_ms  BIGINT      NULL,
    reverted_at        TIMESTAMPTZ NULL,
    error              TEXT        NULL,
    runner             TEXT        NOT NULL,
    baseline           BOOLEAN     NOT NULL DEFAULT false
);
CREATE INDEX IF NOT EXISTS runway_history_entry ON _runway_history (package, name, revision);
CREATE TABLE IF NOT EXISTS _runway_lock (
    id            INTEGER     PRIMARY KEY CHECK (id = 1),
    token         TEXT        NOT NULL,
    owner_host    TEXT        NOT NULL,
    owner_pid     INTEGER     NOT NULL,
    runner        TEXT        NOT NULL,
    acquired_at   TIMESTAMPTZ NOT NULL,
    heartbeat_at  TIMESTAMPTZ NOT NULL
)`

// CreateTables creates the history schema (only if it's missing: CREATE
// SCHEMA needs a privilege a role using an existing schema may lack) and the
// tables. It refuses to start a new history while one is visible on the
// search_path in another schema, where Runway 0.1.0 kept it.
func (d *Driver) CreateTables(ctx context.Context, warn func(string)) error {
	var (
		exists, ours, clash bool
		elsewhere           *string
	)
	err := d.conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1),
  to_regclass(format('%I._runway_history', $1::text)) IS NOT NULL,
  (SELECT n.nspname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE c.oid = to_regclass('_runway_history')),
  current_user = $1 AND current_setting('search_path') LIKE '%$user%'`, d.schema).Scan(&exists, &ours, &elsewhere, &clash)
	if err != nil {
		return err
	}
	if clash && !d.warned {
		d.warned = true
		warn(fmt.Sprintf("the history schema %q has the name of the current role, so with \"$user\" on the search_path, "+
			"unqualified tables the migrations create go into %[1]q as well; choose another history schema, or set the role's search_path", d.schema))
	}
	if !ours && elsewhere != nil && *elsewhere != d.schema {
		o, s := pgx.Identifier{*elsewhere}.Sanitize(), pgx.Identifier{d.schema}.Sanitize()
		return fmt.Errorf("runway's history is in schema %q, but this run keeps it in %q; move it "+
			"(ALTER TABLE %s._runway_history SET SCHEMA %s; ALTER TABLE %s._runway_lock SET SCHEMA %s;) or use %[1]q as the history schema",
			*elsewhere, d.schema, o, s, o, s)
	}
	if !exists {
		if err := d.conn.PgConn().Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{d.schema}.Sanitize()).Close(); err != nil {
			return err
		}
	}
	if err := d.conn.PgConn().Exec(ctx, d.qualify(schema)).Close(); err != nil {
		return err
	}
	if d.restrict {
		return d.conn.PgConn().Exec(ctx, revokeSQL(d.schema)).Close()
	}
	return nil
}

// revokeSQL revokes every privilege on Runway's tables and the history id
// sequence held by anyone but their owner, PUBLIC included.
func revokeSQL(schema string) string {
	lit := "'" + strings.ReplaceAll(schema, "'", "''") + "'"
	return `DO $runway$
DECLARE r record;
BEGIN
  FOR r IN
    SELECT DISTINCT c.oid::regclass AS rel,
           CASE c.relkind WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END AS kind,
           CASE a.grantee WHEN 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END AS who
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    CROSS JOIN LATERAL aclexplode(c.relacl) a
    WHERE n.nspname = ` + lit + `
      AND c.relname IN ('_runway_history', '_runway_lock', '_runway_history_id_seq')
      AND a.grantee <> c.relowner
  LOOP
    EXECUTE format('REVOKE ALL ON %s %s FROM %s', r.kind, r.rel, r.who);
  END LOOP;
END
$runway$`
}

func (d *Driver) IsLockConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (d *Driver) TrySessionLock(ctx context.Context) (bool, bool, error) {
	var ok bool
	err := d.conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, AdvisoryLockKey).Scan(&ok)
	return true, ok, err
}

func (d *Driver) ReleaseSessionLock(ctx context.Context) error {
	_, err := d.conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, AdvisoryLockKey)
	return err
}

// InTransaction uses the protocol's transaction status: 'I' means idle.
func (d *Driver) InTransaction(context.Context) (bool, error) {
	return d.conn.PgConn().TxStatus() != 'I', nil
}

// Copy streams the CSV file as-is with COPY … FROM STDIN.
func (d *Driver) Copy(ctx context.Context, spec *runway.CopySpec, data io.Reader) error {
	_, err := d.conn.PgConn().CopyFrom(ctx, data, CopySQL(spec))
	return err
}

// CopySQL builds the COPY statement for a copy step.
func CopySQL(spec *runway.CopySpec) string {
	lit := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	return fmt.Sprintf("COPY %s (%s) FROM STDIN WITH (FORMAT csv, HEADER %t, DELIMITER %s, QUOTE %s, NULL %s)",
		spec.Table, strings.Join(spec.Columns, ", "), spec.Header,
		lit(string(spec.DelimiterRune())), lit(string(spec.QuoteRune())), lit(spec.NullString()))
}

// SetStatementTimeout sets statement_timeout and lock_timeout. restore puts
// back the previous values, which may be ones the application set itself.
func (d *Driver) SetStatementTimeout(ctx context.Context, timeout time.Duration) (func(context.Context) error, error) {
	var st, lt string
	if err := d.conn.QueryRow(ctx, `SELECT current_setting('statement_timeout'), current_setting('lock_timeout')`).Scan(&st, &lt); err != nil {
		return nil, err
	}
	set := func(ctx context.Context, st, lt string) error {
		_, err := d.conn.Exec(ctx, `SELECT set_config('statement_timeout', $1, false), set_config('lock_timeout', $2, false)`, st, lt)
		return err
	}
	ms := strconv.FormatInt(timeout.Milliseconds(), 10)
	if err := set(ctx, ms, ms); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error { return set(ctx, st, lt) }, nil
}

func (d *Driver) LockOwner(ctx context.Context) (*runway.LockOwner, error) {
	var (
		o   runway.LockOwner
		age float64
	)
	err := d.conn.QueryRow(ctx, d.qualify(`SELECT owner_host, owner_pid, runner, acquired_at::text,
  EXTRACT(EPOCH FROM now() - heartbeat_at)::float8
FROM _runway_lock WHERE id = 1`)).Scan(&o.Host, &o.PID, &o.Runner, &o.AcquiredAt, &age)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.HeartbeatAge = time.Duration(age * float64(time.Second))
	return &o, nil
}

// Tables lists every table in a schema on the search path, except Runway's
// two in the history schema. Other tables in the history schema count: the
// history may share a schema with the application's tables. Tables not in
// the current schema are qualified with their schema.
func (d *Driver) Tables(ctx context.Context) ([]string, error) {
	rows, err := d.conn.Query(ctx, `SELECT CASE WHEN table_schema = current_schema() THEN table_name
            ELSE table_schema || '.' || table_name END
FROM information_schema.tables
WHERE table_schema = ANY (current_schemas(false))
  AND NOT (table_schema = $1 AND table_name IN ('_runway_history', '_runway_lock'))
ORDER BY 1`, d.schema)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
