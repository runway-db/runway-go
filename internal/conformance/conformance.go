// Package conformance runs the case.json conformance cases under
// testdata/cases against a Driver. Layout per case:
//
//	testdata/cases/<case>/case.json
//	testdata/cases/<case>/packages/<dir>/package.json …
//
// Runs refer to packages by <dir>, so one case can hold several versions of
// the same package (e.g. "core" and "core-modified").
package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	runway "github.com/runway-db/runway-go"
)

// Case is one case.json.
type Case struct {
	Engines []string `json:"engines"`
	Runs    []Run    `json:"runs"`
}

// Run is one operation and its expected outcome.
type Run struct {
	Op       string           `json:"op"` // apply, revert, baseline, sql
	Packages []string         `json:"packages"`
	Package  string           `json:"package"` // revert
	Target   *json.RawMessage `json:"target"`  // apply, baseline: {package, entry}; revert: entry
	SQL      []string         `json:"sql"`
	Options  struct {
		DevPackagePolicy    runway.DevPackagePolicy    `json:"dev_package_policy"`
		VerifyFailurePolicy runway.VerifyFailurePolicy `json:"verify_failure_policy"`
		Vars                map[string]string          `json:"vars"`
		BaselineVerify      *bool                      `json:"baseline_verify"`
		AllowExistingTables bool                       `json:"allow_existing_tables"`
	} `json:"options"`
	Expect Expect `json:"expect"`
}

// Expect is a run's expected outcome. History, Warnings and VerifyFailures
// are only checked when present.
type Expect struct {
	Result         string        `json:"result"`
	Error          string        `json:"error"`
	History        *[]HistoryRow `json:"history"`
	Checks         []Check       `json:"checks"`
	Warnings       *int          `json:"warnings"`
	VerifyFailures *int          `json:"verify_failures"`
}

// HistoryRow is the comparable part of a _runway_history row.
type HistoryRow struct {
	Package  string `json:"package"`
	Name     string `json:"name"`
	Revision int    `json:"revision"`
	Type     string `json:"type"`
	Status   string `json:"status"`
	Reverted bool   `json:"reverted,omitempty"`
	Baseline bool   `json:"baseline,omitempty"`
}

// Check runs a query returning one text value.
type Check struct {
	SQL  string `json:"sql"`
	Want string `json:"want"`
}

// Errors maps the guide's error names to sentinels.
var Errors = map[string]error{
	"UnsupportedFormat":         runway.ErrUnsupportedFormat,
	"EngineNotInPackage":        runway.ErrEngineNotInPackage,
	"DuplicatePackage":          runway.ErrDuplicatePackage,
	"MissingDependency":         runway.ErrMissingDependency,
	"RequirementNotMet":         runway.ErrRequirementNotMet,
	"DependencyCycle":           runway.ErrDependencyCycle,
	"LockHeld":                  runway.ErrLockHeld,
	"LockLost":                  runway.ErrLockLost,
	"ResolveRequired":           runway.ErrResolveRequired,
	"HashMismatch":              runway.ErrHashMismatch,
	"DatabaseAhead":             runway.ErrDatabaseAhead,
	"DevPackageRefused":         runway.ErrDevPackageRefused,
	"TargetNotFound":            runway.ErrTargetNotFound,
	"MissingVariable":           runway.ErrMissingVariable,
	"UnknownChange":             runway.ErrUnknownChange,
	"UntrackedDatabase":         runway.ErrUntrackedDatabase,
	"UnverifiedDeploy":          runway.ErrUnverifiedDeploy,
	"StepFailed":                runway.ErrStepFailed,
	"TransactionLeftOpen":       runway.ErrTransactionLeftOpen,
	"VerifyFailed":              runway.ErrVerifyFailed,
	"RevertBlockedByDependents": runway.ErrRevertBlockedByDependents,
	"NoRevertScript":            runway.ErrNoRevertScript,
}

// NewDriver returns a driver on a fresh, empty database for one case.
type NewDriver func(t *testing.T) runway.Driver

// RunAll runs every case under dir that lists engine.
func RunAll(t *testing.T, dir, engine string, newDriver NewDriver) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		caseDir := filepath.Join(dir, e.Name())
		var c Case
		b, err := os.ReadFile(filepath.Join(caseDir, "case.json"))
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields() // a typo must not silently skip an assertion
		if err := dec.Decode(&c); err != nil {
			t.Fatalf("%s/case.json: %v", caseDir, err)
		}
		if !slices.Contains(c.Engines, engine) {
			continue
		}
		t.Run(e.Name(), func(t *testing.T) {
			runCase(t, caseDir, c, newDriver(t))
		})
	}
}

func runCase(t *testing.T, dir string, c Case, d runway.Driver) {
	ctx := context.Background()
	for i, r := range c.Runs {
		where := fmt.Sprintf("run %d (%s %v)", i, r.Op, r.Packages)
		if r.Op == "sql" {
			for _, q := range r.SQL {
				if err := d.ExecScript(ctx, q); err != nil {
					t.Fatalf("%s: %v", where, err)
				}
			}
			continue
		}
		var pkgs []*runway.Package
		for _, name := range r.Packages {
			p, err := runway.Load(os.DirFS(filepath.Join(dir, "packages", name)))
			if err != nil {
				t.Fatalf("%s: loading %s: %v", where, name, err)
			}
			pkgs = append(pkgs, p)
		}
		m := runway.New(d, runway.Options{
			LockTimeout:         2 * time.Second,
			DevPackagePolicy:    r.Options.DevPackagePolicy,
			VerifyFailurePolicy: r.Options.VerifyFailurePolicy,
			Vars:                r.Options.Vars,
			SkipBaselineVerify:  r.Options.BaselineVerify != nil && !*r.Options.BaselineVerify,
			AllowExistingTables: r.Options.AllowExistingTables,
			Runner:              "runway-go/conformance",
			Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		res, err := run(ctx, m, r, pkgs)
		checkOutcome(t, where, r.Expect, res, err)
		if r.Expect.History != nil {
			got := history(t, ctx, d, m)
			want := *r.Expect.History
			if want == nil {
				want = []HistoryRow{}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s: history\n got  %+v\n want %+v", where, got, want)
			}
		}
		for _, chk := range r.Expect.Checks {
			rows, err := d.Query(ctx, chk.SQL)
			if err != nil {
				t.Errorf("%s: check %q: %v", where, chk.SQL, err)
				continue
			}
			var got string
			if !rows.Next() {
				t.Errorf("%s: check %q: no rows (%v)", where, chk.SQL, rows.Err())
			} else if err := rows.Scan(&got); err != nil {
				t.Errorf("%s: check %q: %v", where, chk.SQL, err)
			} else if got != chk.Want {
				t.Errorf("%s: check %q = %q, want %q", where, chk.SQL, got, chk.Want)
			}
			rows.Close()
		}
	}
}

func run(ctx context.Context, m *runway.Migrator, r Run, pkgs []*runway.Package) (*runway.Result, error) {
	switch r.Op {
	case "apply":
		if r.Target == nil {
			return m.Apply(ctx, pkgs)
		}
		var tgt runway.Target
		if err := json.Unmarshal(*r.Target, &tgt); err != nil {
			return nil, err
		}
		return m.ApplyTo(ctx, pkgs, tgt)
	case "baseline":
		var tgt runway.Target
		if r.Target == nil {
			return nil, errors.New("baseline needs a target")
		}
		if err := json.Unmarshal(*r.Target, &tgt); err != nil {
			return nil, err
		}
		return m.Baseline(ctx, pkgs, tgt)
	case "revert":
		if r.Target == nil {
			return m.Revert(ctx, pkgs, r.Package)
		}
		var ref runway.EntryRef
		if err := json.Unmarshal(*r.Target, &ref); err != nil {
			return nil, err
		}
		return m.RevertTo(ctx, pkgs, r.Package, ref)
	}
	return nil, fmt.Errorf("unknown op %q", r.Op)
}

func checkOutcome(t *testing.T, where string, want Expect, res *runway.Result, err error) {
	t.Helper()
	if want.Error != "" {
		sentinel, ok := Errors[want.Error]
		if !ok {
			t.Fatalf("%s: unknown error name %q in case.json", where, want.Error)
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("%s: got error %v, want %s", where, err, want.Error)
		}
		return
	}
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", where, err)
	}
	if want.Warnings != nil && len(res.Warnings) != *want.Warnings {
		t.Errorf("%s: got warnings %q, want %d", where, res.Warnings, *want.Warnings)
	}
	if want.VerifyFailures != nil && len(res.VerifyFailures) != *want.VerifyFailures {
		t.Errorf("%s: got verify failures %v, want %d", where, res.VerifyFailures, *want.VerifyFailures)
	}
}

func history(t *testing.T, ctx context.Context, d runway.Driver, m *runway.Migrator) []HistoryRow {
	t.Helper()
	// Validation errors happen before the tables exist.
	if err := d.CreateTables(ctx, func(string) {}); err != nil {
		t.Fatal(err)
	}
	rows, err := m.History(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := []HistoryRow{}
	for _, r := range rows {
		out = append(out, HistoryRow{Package: r.Package, Name: r.Entry.Name, Revision: r.Entry.Revision,
			Type: string(r.Entry.Type), Status: r.Status, Reverted: r.Reverted, Baseline: r.Baseline})
	}
	return out
}
