package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	runway "github.com/runway-db/runway-go"
	"github.com/runway-db/runway-go/internal/conformance"
	"github.com/runway-db/runway-go/postgres"
)

// The tests need a Postgres server where they may create databases. With
// RUNWAY_TEST_POSTGRES_URL set (e.g. postgres://runway:runway@127.0.0.1:55432/runway)
// they use that server; otherwise TestMain starts a postgres:18 container
// with testcontainers and removes it afterwards. Without Docker (or Podman),
// the Postgres tests skip, saying why, unless RUNWAY_TEST_REQUIRE_POSTGRES is
// set (as in CI), which makes that a failure.
var (
	pgURL     string // admin URL of the server under test
	pgSkipped string // why there's no server, if there isn't
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	var ctr *tcpostgres.PostgresContainer
	if pgURL = os.Getenv("RUNWAY_TEST_POSTGRES_URL"); pgURL == "" {
		var err error
		ctr, err = tcpostgres.Run(ctx, "postgres:18",
			tcpostgres.WithUsername("runway"), tcpostgres.WithPassword("runway"), tcpostgres.WithDatabase("runway"),
			tcpostgres.BasicWaitStrategies())
		if err == nil {
			pgURL, err = ctr.ConnectionString(ctx, "sslmode=disable")
		}
		if err != nil {
			pgSkipped = "no RUNWAY_TEST_POSTGRES_URL, and starting a Postgres container failed: " + err.Error()
			if strings.Contains(err.Error(), "reaper") {
				pgSkipped += " (on Podman, set TESTCONTAINERS_RYUK_DISABLED=true; mise does)"
			}
		}
	}
	if pgSkipped != "" && os.Getenv("RUNWAY_TEST_REQUIRE_POSTGRES") != "" {
		fmt.Fprintln(os.Stderr, "RUNWAY_TEST_REQUIRE_POSTGRES is set, but "+pgSkipped)
		os.Exit(1)
	}
	code := m.Run()
	if ctr != nil {
		_ = testcontainers.TerminateContainer(ctr)
	}
	os.Exit(code)
}

func adminURL(t *testing.T) string {
	if pgURL == "" {
		t.Skip(pgSkipped)
	}
	return pgURL
}

var dbSeq atomic.Int64

// freshDB creates an empty database and returns a config for it.
func freshDB(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("runway_test_%d_%d", os.Getpid(), dbSeq.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin, err := pgx.Connect(ctx, adminURL(t))
		if err != nil {
			return
		}
		defer admin.Close(ctx)
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
	})
	cfg, err := pgx.ParseConfig(adminURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = name
	return cfg
}

func connect(t *testing.T, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(ctx) })
	return conn
}

func TestConformance(t *testing.T) {
	adminURL(t)
	conformance.RunAll(t, "../testdata/cases", runway.EnginePostgres, func(t *testing.T) runway.Driver {
		// Case SQL and scripts name the history tables unqualified, so the
		// history schema goes first on the search_path.
		cfg := freshDB(t)
		cfg.RuntimeParams["search_path"] = "conformance, public"
		return postgres.New(connect(t, cfg), postgres.HistorySchema("conformance"))
	})
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func load(t *testing.T, caseName, dir string) *runway.Package {
	t.Helper()
	p, err := runway.Load(os.DirFS("../testdata/cases/" + caseName + "/packages/" + dir))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A second runner waits for the session lock and fails with LockHeld,
// naming the owner.
func TestLockHeld(t *testing.T) {
	url := freshDB(t)
	ctx := context.Background()
	holder := postgres.New(connect(t, url))
	core := load(t, "apply_and_reapply", "core")

	// Simulate a live runner: session lock plus lock row.
	if _, err := runway.New(holder, runway.Options{Logger: quiet()}).Apply(ctx, []*runway.Package{core}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := holder.TrySessionLock(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `INSERT INTO _runway_lock VALUES (1, 'tok', 'otherhost', 42, 'someone/1.0', now(), now())`); err != nil {
		t.Fatal(err)
	}

	m := runway.New(postgres.New(connect(t, url)), runway.Options{LockTimeout: 300 * time.Millisecond, Logger: quiet()})
	_, err := m.Apply(ctx, []*runway.Package{core})
	var held *runway.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("got %v, want LockHeldError", err)
	}
	if held.Owner == nil || held.Owner.Host != "otherhost" || held.Owner.PID != 42 {
		t.Fatalf("owner = %+v", held.Owner)
	}
}

// Holding the session lock means any lock row is stale: it's replaced with a
// warning.
func TestStaleLockRowReplaced(t *testing.T) {
	url := freshDB(t)
	ctx := context.Background()
	d := postgres.New(connect(t, url))
	if err := d.CreateTables(ctx, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO _runway_lock VALUES (1, 'tok', 'crashed', 7, 'old/1.0', now(), now())`); err != nil {
		t.Fatal(err)
	}
	res, err := runway.New(d, runway.Options{Logger: quiet()}).Apply(ctx, []*runway.Package{load(t, "apply_and_reapply", "core")})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "crashed") }) {
		t.Fatalf("warnings = %q", res.Warnings)
	}
	// Lock row and session lock are released afterwards.
	owner, err := d.LockOwner(ctx)
	if err != nil || owner != nil {
		t.Fatalf("lock row after run: %+v, %v", owner, err)
	}
	other := postgres.New(connect(t, url))
	if _, ok, err := other.TrySessionLock(ctx); err != nil || !ok {
		t.Fatalf("session lock still held: %v %v", ok, err)
	}
}

// Re-verify sets statement and lock timeouts, then restores the values the
// application had set (not the server defaults).
func TestVerifyTimeoutRestored(t *testing.T) {
	ctx := context.Background()
	conn := connect(t, freshDB(t))
	if _, err := conn.Exec(ctx, "SET statement_timeout = '12s'; SET lock_timeout = '3s'"); err != nil {
		t.Fatal(err)
	}
	m := runway.New(postgres.New(conn), runway.Options{Logger: quiet()})
	if _, err := m.Apply(ctx, []*runway.Package{load(t, "apply_and_reapply", "core-next")}); err != nil {
		t.Fatal(err)
	}
	var st, lt string
	if err := conn.QueryRow(ctx, "SELECT current_setting('statement_timeout'), current_setting('lock_timeout')").Scan(&st, &lt); err != nil {
		t.Fatal(err)
	}
	if st != "12s" || lt != "3s" {
		t.Fatalf("timeouts not restored: statement_timeout=%s lock_timeout=%s", st, lt)
	}
}

func TestCopySQL(t *testing.T) {
	null := "N'A"
	got := postgres.CopySQL(&runway.CopySpec{Table: `"Users"`, Columns: []string{"a", "b"}, Header: true, Delimiter: ";", Quote: "'", Null: &null})
	want := `COPY "Users" (a, b) FROM STDIN WITH (FORMAT csv, HEADER true, DELIMITER ';', QUOTE '''', NULL 'N''A')`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func applyCore(t *testing.T, d *postgres.Driver) (*runway.Result, error) {
	t.Helper()
	return runway.New(d, runway.Options{Logger: quiet()}).Apply(context.Background(), []*runway.Package{load(t, "apply_and_reapply", "core")})
}

func regclass(t *testing.T, conn *pgx.Conn, name string) bool {
	t.Helper()
	var ok bool
	if err := conn.QueryRow(context.Background(), "SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// The history tables live in "runway" by default, or in HistorySchema
// (quoted as an identifier), never on the search_path.
func TestHistorySchema(t *testing.T) {
	conn := connect(t, freshDB(t))
	if _, err := applyCore(t, postgres.New(conn)); err != nil {
		t.Fatal(err)
	}
	if !regclass(t, conn, "runway._runway_history") || !regclass(t, conn, "runway._runway_lock") || regclass(t, conn, "public._runway_history") {
		t.Fatal("history tables are not (only) in schema runway")
	}

	conn = connect(t, freshDB(t))
	d := postgres.New(conn, postgres.HistorySchema(`Odd "Schema"`))
	if _, err := applyCore(t, d); err != nil {
		t.Fatal(err)
	}
	if !regclass(t, conn, `"Odd ""Schema"""._runway_history`) {
		t.Fatal("history table not in the custom schema")
	}
	rows, err := runway.New(d, runway.Options{Logger: quiet()}).History(context.Background())
	if err != nil || len(rows) != 3 {
		t.Fatalf("history = %v, %v", rows, err)
	}
}

// A history left on the search_path by Runway 0.1.0 must not be silently
// replaced by a new, empty one (which would re-run every change).
func TestOldHistoryRefused(t *testing.T) {
	ctx := context.Background()
	conn := connect(t, freshDB(t))
	if _, err := conn.Exec(ctx, "CREATE TABLE public._runway_history (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	_, err := applyCore(t, postgres.New(conn))
	if err == nil || !strings.Contains(err.Error(), `"public"`) || !strings.Contains(err.Error(), "SET SCHEMA") {
		t.Fatalf("got %v, want an error naming schema public and the SET SCHEMA fix", err)
	}
	if regclass(t, conn, "runway._runway_history") {
		t.Fatal("a second history was created")
	}
}

// RestrictHistory revokes every privilege on Runway's tables and sequence
// held by anyone but the owner, PUBLIC included.
func TestRestrictHistory(t *testing.T) {
	ctx := context.Background()
	conn := connect(t, freshDB(t))
	role := fmt.Sprintf("runway_reader_%d_%d", os.Getpid(), dbSeq.Add(1))
	if _, err := conn.Exec(ctx, "CREATE ROLE "+role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, "DROP OWNED BY "+role)
		_, _ = conn.Exec(ctx, "DROP ROLE "+role)
	})
	if _, err := applyCore(t, postgres.New(conn)); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{
		"GRANT SELECT, INSERT ON runway._runway_history, runway._runway_lock TO PUBLIC, " + role,
		"GRANT USAGE ON SEQUENCE runway._runway_history_id_seq TO " + role,
	} {
		if _, err := conn.Exec(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	foreign := func() int {
		var n int
		err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  CROSS JOIN LATERAL aclexplode(c.relacl) a
  WHERE n.nspname = 'runway' AND c.relname IN ('_runway_history', '_runway_lock', '_runway_history_id_seq')
    AND a.grantee <> c.relowner`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if foreign() == 0 {
		t.Fatal("setup: grants not visible")
	}
	if _, err := applyCore(t, postgres.New(conn)); err != nil {
		t.Fatal(err)
	}
	if foreign() == 0 {
		t.Fatal("privileges revoked without RestrictHistory")
	}
	if _, err := applyCore(t, postgres.New(conn, postgres.RestrictHistory())); err != nil {
		t.Fatal(err)
	}
	if n := foreign(); n != 0 {
		t.Fatalf("%d foreign privileges left after RestrictHistory", n)
	}
}

// A history schema named like the role, with "$user" on the search_path,
// catches the migrations' unqualified tables too: warn about it once.
func TestSchemaNamedLikeRoleWarns(t *testing.T) {
	ctx := context.Background()
	conn := connect(t, freshDB(t))
	var user string
	if err := conn.QueryRow(ctx, "SELECT current_user").Scan(&user); err != nil {
		t.Fatal(err)
	}
	d := postgres.New(conn, postgres.HistorySchema(user))
	count := func(res *runway.Result) int {
		n := 0
		for _, w := range res.Warnings {
			if strings.Contains(w, "name of the current role") {
				n++
			}
		}
		return n
	}
	res, err := applyCore(t, d)
	if err != nil || count(res) != 1 {
		t.Fatalf("first run: warnings %q, %v", res.Warnings, err)
	}
	if res, err = applyCore(t, d); err != nil || count(res) != 0 {
		t.Fatalf("second run with the same driver warned again: %q, %v", res.Warnings, err)
	}
	// A fresh database: in this one the guard rightly finds the history above.
	other := connect(t, freshDB(t))
	if res, err = applyCore(t, postgres.New(other, postgres.HistorySchema("elsewhere"))); err != nil || count(res) != 0 {
		t.Fatalf("other schema warned: %q, %v", res.Warnings, err)
	}
}

// With the history in the application's own schema, the application's tables
// there count, Runway's own don't.
func TestUntrackedDatabaseInHistorySchema(t *testing.T) {
	ctx := context.Background()
	conn := connect(t, freshDB(t))
	d := postgres.New(conn, postgres.HistorySchema("public"))
	// Runway's tables alone (a run that failed early, say) aren't "tables".
	if err := d.CreateTables(ctx, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if tables, err := d.Tables(ctx); err != nil || len(tables) != 0 {
		t.Fatalf("tables = %v, %v; want none", tables, err)
	}
	if _, err := conn.Exec(ctx, "CREATE TABLE public.legacy (id INTEGER); CREATE SCHEMA off_path; CREATE TABLE off_path.hidden (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	_, err := applyCore(t, d)
	var u *runway.UntrackedDatabaseError
	if !errors.As(err, &u) || strings.Join(u.Tables, ",") != "legacy" {
		t.Fatalf("got %v; want UntrackedDatabase naming only legacy", err)
	}
	res, err := runway.New(d, runway.Options{Logger: quiet(), AllowExistingTables: true}).
		Apply(ctx, []*runway.Package{load(t, "apply_and_reapply", "core")})
	if err != nil || len(res.Applied) != 3 {
		t.Fatalf("with AllowExistingTables: %v, %v", res, err)
	}
}
