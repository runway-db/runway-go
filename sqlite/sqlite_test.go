package sqlite_test

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	runway "github.com/runway-db/runway-go"
	"github.com/runway-db/runway-go/internal/conformance"
	"github.com/runway-db/runway-go/sqlite"
)

// open returns a dedicated connection to a fresh database file.
func open(t *testing.T) (*sql.DB, *sql.Conn) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return db, conn
}

func TestConformance(t *testing.T) {
	conformance.RunAll(t, "../testdata/cases", runway.EngineSQLite, func(t *testing.T) runway.Driver {
		_, conn := open(t)
		return sqlite.New(conn)
	})
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// SQLite has no session lock: a held lock row blocks until LockTimeout, and a
// stale one is never taken over automatically.
func TestLockHeldNeverTakenOver(t *testing.T) {
	ctx := context.Background()
	_, conn := open(t)
	d := sqlite.New(conn)
	if err := d.CreateTables(ctx, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `INSERT INTO _runway_lock VALUES (1, 'tok', 'otherhost', 42, 'someone/1.0', '2020-01-01 00:00:00', '2020-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	core, err := runway.Load(os.DirFS("../testdata/cases/apply_and_reapply/packages/core"))
	if err != nil {
		t.Fatal(err)
	}
	m := runway.New(d, runway.Options{LockTimeout: 300 * time.Millisecond, Logger: quiet()})
	_, err = m.Apply(ctx, []*runway.Package{core})
	var held *runway.LockHeldError
	if !errors.As(err, &held) {
		t.Fatalf("got %v, want LockHeldError", err)
	}
	if held.Owner == nil || held.Owner.Host != "otherhost" || held.Owner.HeartbeatAge < 24*time.Hour {
		t.Fatalf("owner = %+v", held.Owner)
	}
	if !strings.Contains(err.Error(), "otherhost") {
		t.Fatalf("message lacks owner: %v", err)
	}
	rows, err := m.History(ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("history = %v, %v", rows, err)
	}
}

// A zipped package loads through the same fs.FS path as an exploded one.
func TestZipPackage(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if err := zw.AddFS(os.DirFS("../testdata/cases/apply_and_reapply/packages/core")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	core, err := runway.Load(zr)
	if err != nil {
		t.Fatal(err)
	}
	_, conn := open(t)
	res, err := runway.New(sqlite.New(conn), runway.Options{Logger: quiet()}).Apply(ctx, []*runway.Package{core})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 3 {
		t.Fatalf("applied %d entries, want 3", len(res.Applied))
	}
}

// A copy step outside any script transaction is wrapped in its own.
func TestCopyOutsideTransaction(t *testing.T) {
	ctx := context.Background()
	_, conn := open(t)
	d := sqlite.New(conn)
	if err := d.ExecScript(ctx, "CREATE TABLE t (a TEXT, b TEXT)"); err != nil {
		t.Fatal(err)
	}
	spec := &runway.CopySpec{Table: "t", Columns: []string{"a", "b"}, File: "x.csv"}
	if err := d.Copy(ctx, spec, strings.NewReader("1,\n2,\"\"\n")); err != nil {
		t.Fatal(err)
	}
	if open, err := d.InTransaction(ctx); err != nil || open {
		t.Fatalf("transaction left open: %v %v", open, err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM t WHERE b IS NULL").Scan(&n); err != nil || n != 1 {
		t.Fatalf("NULL rows = %d, %v", n, err)
	}
	// A bad row rolls the whole step back, and the error names its line.
	err := d.Copy(ctx, spec, strings.NewReader("3,\"x\ny\"\n4\n"))
	if err == nil || err.Error() != "x.csv line 3: 1 fields, but 2 columns" {
		t.Fatalf("got %v, want the short record on line 3", err)
	}
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows = %d, %v; want 2", n, err)
	}
}

// UntrackedDatabase names a few tables, not every one, and never SQLite's
// or Runway's own.
func TestUntrackedDatabaseNamesAFew(t *testing.T) {
	ctx := context.Background()
	_, conn := open(t)
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		if _, err := conn.ExecContext(ctx, "CREATE TABLE "+name+" (id INTEGER PRIMARY KEY AUTOINCREMENT)"); err != nil { // AUTOINCREMENT creates sqlite_sequence
			t.Fatal(err)
		}
	}
	core, err := runway.Load(os.DirFS("../testdata/cases/apply_and_reapply/packages/core"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = runway.New(sqlite.New(conn), runway.Options{Logger: quiet()}).Apply(ctx, []*runway.Package{core})
	var u *runway.UntrackedDatabaseError
	if !errors.As(err, &u) || strings.Join(u.Tables, ",") != "a,b,c,d,e" || u.More != 2 {
		t.Fatalf("got %v (%+v)", err, u)
	}
	if !strings.Contains(err.Error(), "(a, b, c, d, e and 2 more)") {
		t.Errorf("message: %v", err)
	}
}
