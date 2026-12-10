// Package runway applies and reverts Runway packages: migrations built by
// `runway package` from a Runway project.
//
// A Migrator wraps one dedicated database connection (a Driver, from the
// postgres or sqlite subpackage) and applies a list of packages loaded with
// Load:
//
//	core, _ := runway.Load(coreFS)
//	app, _ := runway.Load(appFS)
//	m := runway.New(postgres.New(conn), runway.Options{})
//	res, err := m.Apply(ctx, []*runway.Package{core, app})
package runway

import (
	"fmt"
	"log/slog"
	"time"
)

// Version is this library's version, recorded in history via the default Runner.
const Version = "0.1.0-dev" // x-release-please-version

// DevPackagePolicy says what to do when a development package (release:
// false) heads to a database that already has a plan applied.
type DevPackagePolicy string

const (
	DevPackageWarn   DevPackagePolicy = "warn"
	DevPackageRefuse DevPackagePolicy = "refuse"
	DevPackageAllow  DevPackagePolicy = "allow"
)

// VerifyFailurePolicy says what to do when re-verify fails after a run.
type VerifyFailurePolicy string

const (
	VerifyWarn  VerifyFailurePolicy = "warn"
	VerifyError VerifyFailurePolicy = "error"
)

// Options configure a Migrator. The zero value uses the defaults.
type Options struct {
	// LockTimeout is how long to wait for the lock. Default 5 minutes.
	LockTimeout time.Duration
	// DevPackagePolicy defaults to DevPackageWarn.
	DevPackagePolicy DevPackagePolicy
	// VerifyFailurePolicy defaults to VerifyWarn.
	VerifyFailurePolicy VerifyFailurePolicy
	// Vars gives run-time variable values by name, shared by every package in
	// a run. Variables without a value here use their package's default;
	// one with neither fails with MissingVariable before anything runs.
	Vars map[string]string
	// SkipBaselineVerify turns off running verify steps before Baseline
	// records entries (the guide's BaselineVerify option, inverted so the
	// zero value keeps the default: verify).
	SkipBaselineVerify bool
	// Runner is recorded in history and the lock row. Default "runway-go/<Version>".
	Runner string
	// VerifyStatementTimeout bounds each re-verify statement. Default 30 seconds.
	VerifyStatementTimeout time.Duration
	// AllowExistingTables lets Apply run on a database whose history is
	// empty but which already has tables. Off by default, such a database
	// fails with UntrackedDatabase: it was usually migrated by another tool
	// and should be baselined (see Baseline), since applying would run every
	// change again.
	AllowExistingTables bool

	// Logger receives warnings and progress. Default slog.Default().
	Logger *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.LockTimeout <= 0 {
		o.LockTimeout = 5 * time.Minute
	}
	if o.DevPackagePolicy == "" {
		o.DevPackagePolicy = DevPackageWarn
	}
	if o.VerifyFailurePolicy == "" {
		o.VerifyFailurePolicy = VerifyWarn
	}
	if o.Runner == "" {
		o.Runner = "runway-go/" + Version
	}
	if o.VerifyStatementTimeout <= 0 {
		o.VerifyStatementTimeout = 30 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// Migrator applies and reverts packages over one dedicated connection. It is
// not safe for concurrent use; run one operation at a time.
type Migrator struct {
	db   Driver
	opts Options
	log  *slog.Logger
}

// New returns a Migrator using driver for every statement.
func New(driver Driver, opts Options) *Migrator {
	opts = opts.withDefaults()
	return &Migrator{db: driver, opts: opts, log: opts.Logger}
}

// Target stops a run after a given entry. Package's transitive dependencies
// are applied in full and Package up to and including Entry; other packages
// aren't touched. A change Entry without a revision (Change(name, 0)) means
// the newest revision of that name.
type Target struct {
	Package string
	Entry   EntryRef
}

// AppliedEntry is one entry applied (or reverted) by a run.
type AppliedEntry struct {
	Package  string
	Entry    EntryRef
	Duration time.Duration
}

// Result reports what a run did.
type Result struct {
	// Applied lists entries applied by Apply, or reverted by Revert, in order.
	Applied []AppliedEntry
	// VerifyFailures lists re-verify failures tolerated under VerifyWarn.
	VerifyFailures []error
	// Warnings lists non-fatal problems that were also logged.
	Warnings []string
}

func (r *Result) warn(log *slog.Logger, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	log.Warn(msg)
	r.Warnings = append(r.Warnings, msg)
}
