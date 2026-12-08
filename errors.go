package runway

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sentinel errors, one per error kind in the client library guide. Every
// detailed error type below matches its sentinel with errors.Is, and can be
// unpacked with errors.As for details.
var (
	ErrUnsupportedFormat         = errors.New("runway: unsupported package format")
	ErrEngineNotInPackage        = errors.New("runway: engine not in package")
	ErrDuplicatePackage          = errors.New("runway: duplicate package")
	ErrMissingDependency         = errors.New("runway: missing dependency")
	ErrUnknownChange             = errors.New("runway: unknown change")
	ErrUntrackedDatabase         = errors.New("runway: untracked database")
	ErrUnverifiedDeploy          = errors.New("runway: unverified deploy")
	ErrRequirementNotMet         = errors.New("runway: requirement not met")
	ErrDependencyCycle           = errors.New("runway: dependency cycle")
	ErrLockHeld                  = errors.New("runway: lock held")
	ErrLockLost                  = errors.New("runway: lock lost")
	ErrResolveRequired           = errors.New("runway: resolve required")
	ErrHashMismatch              = errors.New("runway: hash mismatch")
	ErrDatabaseAhead             = errors.New("runway: database ahead of package")
	ErrDevPackageRefused         = errors.New("runway: development package refused")
	ErrTargetNotFound            = errors.New("runway: target not found")
	ErrMissingVariable           = errors.New("runway: missing variable")
	ErrStepFailed                = errors.New("runway: step failed")
	ErrTransactionLeftOpen       = errors.New("runway: transaction left open")
	ErrVerifyFailed              = errors.New("runway: verify failed")
	ErrRevertBlockedByDependents = errors.New("runway: revert blocked by dependents")
	ErrNoRevertScript            = errors.New("runway: no revert script")
)

// UnsupportedFormatError: package.json's format isn't 2.
type UnsupportedFormatError struct {
	Package string
	Format  int
}

func (e *UnsupportedFormatError) Error() string {
	return fmt.Sprintf("runway: package %q has format %d; this library supports format %d", e.Package, e.Format, FormatVersion)
}
func (e *UnsupportedFormatError) Is(t error) bool { return t == ErrUnsupportedFormat }

// EngineNotInPackageError: the package wasn't compiled for the engine in use.
type EngineNotInPackageError struct{ Package, Engine string }

func (e *EngineNotInPackageError) Error() string {
	return fmt.Sprintf("runway: package %q was not compiled for engine %q", e.Package, e.Engine)
}
func (e *EngineNotInPackageError) Is(t error) bool { return t == ErrEngineNotInPackage }

// DuplicatePackageError: two supplied packages share a name.
type DuplicatePackageError struct{ Package string }

func (e *DuplicatePackageError) Error() string {
	return fmt.Sprintf("runway: package %q was supplied more than once", e.Package)
}
func (e *DuplicatePackageError) Is(t error) bool { return t == ErrDuplicatePackage }

// MissingDependencyError: a dependency isn't in the supplied package list.
type MissingDependencyError struct{ Package, Dependency string }

func (e *MissingDependencyError) Error() string {
	return fmt.Sprintf("runway: package %q depends on %q, which was not supplied", e.Package, e.Dependency)
}
func (e *MissingDependencyError) Is(t error) bool { return t == ErrMissingDependency }

// UnknownChangeError: verify_after or a change's requires (in change.json)
// names a change that isn't in the engine's sequence.
type UnknownChangeError struct {
	Package, Engine string
	By              *EntryRef // the change whose requires names it; nil for verify_after
	Change          EntryRef
}

func (e *UnknownChangeError) Error() string {
	where := e.Engine + " verify_after"
	if e.By != nil {
		where = fmt.Sprintf("%s change %s: requires", e.Engine, e.By)
	}
	return fmt.Sprintf("runway: package %q: %s lists %s, which is not in the sequence", e.Package, where, e.Change)
}
func (e *UnknownChangeError) Is(t error) bool { return t == ErrUnknownChange }

// RequirementNotMetError: a required item is missing from a dependency.
type RequirementNotMetError struct {
	Package, Dependency string
	Requirement         EntryRef
	Engine              string
}

func (e *RequirementNotMetError) Error() string {
	return fmt.Sprintf("runway: package %q requires %s from %q, which its %s sequence does not contain", e.Package, e.Requirement, e.Dependency, e.Engine)
}
func (e *RequirementNotMetError) Is(t error) bool { return t == ErrRequirementNotMet }

// DependencyCycleError: packages depend on each other in a cycle.
type DependencyCycleError struct{ Packages []string }

func (e *DependencyCycleError) Error() string {
	return fmt.Sprintf("runway: packages depend on each other in a cycle: %s", strings.Join(e.Packages, ", "))
}
func (e *DependencyCycleError) Is(t error) bool { return t == ErrDependencyCycle }

// LockOwner describes whoever holds the _runway_lock row.
type LockOwner struct {
	Host         string
	PID          int
	Runner       string
	AcquiredAt   string        // as stored by the database
	HeartbeatAge time.Duration // how long ago the last heartbeat was
}

// LockHeldError: the lock wasn't acquired within LockTimeout.
type LockHeldError struct {
	Owner   *LockOwner // nil if no lock row was found (e.g. session lock held by someone mid-setup)
	Timeout time.Duration
}

func (e *LockHeldError) Error() string {
	if e.Owner == nil {
		return fmt.Sprintf("runway: could not acquire the migration lock within %s", e.Timeout)
	}
	o := e.Owner
	return fmt.Sprintf("runway: could not acquire the migration lock within %s: held by %s (pid %d, %s) since %s, last heartbeat %s ago",
		e.Timeout, o.Host, o.PID, o.Runner, o.AcquiredAt, o.HeartbeatAge.Round(time.Second))
}
func (e *LockHeldError) Is(t error) bool { return t == ErrLockHeld }

// LockLostError: a heartbeat or release found no lock row with our token,
// meaning someone ran `runway unlock` or otherwise took the lock away.
type LockLostError struct{ Token string }

func (e *LockLostError) Error() string {
	return "runway: the migration lock was lost (removed by `runway unlock` or another process); stopping"
}
func (e *LockLostError) Is(t error) bool { return t == ErrLockLost }

// ResolveRequiredError: history has a row left in status 'running'.
type ResolveRequiredError struct {
	Package string
	Entry   EntryRef
	RowID   int64
}

func (e *ResolveRequiredError) Error() string {
	return fmt.Sprintf("runway: %s %s in package %q was interrupted while running (history id %d); run `runway resolve`", e.Entry.Type, e.Entry, e.Package, e.RowID)
}
func (e *ResolveRequiredError) Is(t error) bool { return t == ErrResolveRequired }

// HashMismatchError: an applied change differs from the supplied package.
type HashMismatchError struct {
	Package     string
	Entry       EntryRef
	Released    bool
	AppliedHash string
	PackageHash string
}

func (e *HashMismatchError) Error() string {
	if e.Released {
		return fmt.Sprintf("runway: released %s %s in package %q was modified after being applied", e.Entry.Type, e.Entry, e.Package)
	}
	return fmt.Sprintf("runway: unreleased %s %s in package %q was modified after being applied; run `runway rebase`", e.Entry.Type, e.Entry, e.Package)
}
func (e *HashMismatchError) Is(t error) bool { return t == ErrHashMismatch }

// DatabaseAheadError: history has applied entries the package doesn't contain.
type DatabaseAheadError struct {
	Package string
	Entries []EntryRef
}

func (e *DatabaseAheadError) Error() string {
	names := make([]string, len(e.Entries))
	for i, r := range e.Entries {
		names[i] = r.String()
	}
	return fmt.Sprintf("runway: the database has entries applied for package %q that the supplied package does not contain: %s", e.Package, strings.Join(names, ", "))
}
func (e *DatabaseAheadError) Is(t error) bool { return t == ErrDatabaseAhead }

// DevPackageRefusedError: DevPackagePolicy is DevPackageRefuse.
type DevPackageRefusedError struct{ Packages []string }

func (e *DevPackageRefusedError) Error() string {
	return fmt.Sprintf("runway: refusing to apply development packages (%s) to a database that has a released plan applied", strings.Join(e.Packages, ", "))
}
func (e *DevPackageRefusedError) Is(t error) bool { return t == ErrDevPackageRefused }

// TargetNotFoundError: the requested target doesn't exist.
type TargetNotFoundError struct {
	Package string
	Entry   *EntryRef
	Reason  string
}

func (e *TargetNotFoundError) Error() string {
	if e.Entry == nil {
		return fmt.Sprintf("runway: target package %q not found", e.Package)
	}
	s := fmt.Sprintf("runway: target %s not found in package %q", e.Entry, e.Package)
	if e.Reason != "" {
		s += ": " + e.Reason
	}
	return s
}
func (e *TargetNotFoundError) Is(t error) bool { return t == ErrTargetNotFound }

// MissingVariableError: a package uses a variable with no value given and no default.
type MissingVariableError struct{ Package, Variable string }

func (e *MissingVariableError) Error() string {
	return fmt.Sprintf("runway: package %q needs a value for variable %q (set it in Options.Vars)", e.Package, e.Variable)
}
func (e *MissingVariableError) Is(t error) bool { return t == ErrMissingVariable }

// Script names a change script.
type Script string

const (
	ScriptDeploy Script = "deploy"
	ScriptRevert Script = "revert"
	ScriptVerify Script = "verify"
)

// StepFailedError: a step errored.
type StepFailedError struct {
	Package   string
	Change    string
	Revision  int
	Script    Script
	StepIndex int
	Source    Source
	Err       error // the database error
}

func (e *StepFailedError) Error() string {
	return fmt.Sprintf("runway: %s@%d %s step %d (%s) in package %q failed: %v",
		e.Change, e.Revision, e.Script, e.StepIndex, e.Source, e.Package, e.Err)
}
func (e *StepFailedError) Is(t error) bool { return t == ErrStepFailed }
func (e *StepFailedError) Unwrap() error   { return e.Err }

// TransactionLeftOpenError: a script finished inside a transaction.
type TransactionLeftOpenError struct {
	Package  string
	Change   string
	Revision int
	Script   Script
}

func (e *TransactionLeftOpenError) Error() string {
	return fmt.Sprintf("runway: %s@%d %s script in package %q left a transaction open; it was rolled back", e.Change, e.Revision, e.Script, e.Package)
}
func (e *TransactionLeftOpenError) Is(t error) bool { return t == ErrTransactionLeftOpen }

// VerifyFailedError: re-verify failed with VerifyFailurePolicy = VerifyError.
type VerifyFailedError struct{ Failures []error }

func (e *VerifyFailedError) Error() string {
	msgs := make([]string, len(e.Failures))
	for i, f := range e.Failures {
		msgs[i] = f.Error()
	}
	return "runway: re-verify failed: " + strings.Join(msgs, "; ")
}
func (e *VerifyFailedError) Is(t error) bool { return t == ErrVerifyFailed }
func (e *VerifyFailedError) Unwrap() []error { return e.Failures }

// RevertBlockedByDependentsError: another supplied package depends on the one
// being reverted and has applied rows.
type RevertBlockedByDependentsError struct {
	Package    string
	Dependents []string
}

func (e *RevertBlockedByDependentsError) Error() string {
	return fmt.Sprintf("runway: cannot revert package %q: packages %s depend on it and are applied; revert them first",
		e.Package, strings.Join(e.Dependents, ", "))
}
func (e *RevertBlockedByDependentsError) Is(t error) bool { return t == ErrRevertBlockedByDependents }

// NoRevertScriptError: a change to revert has no revert script.
type NoRevertScriptError struct {
	Package string
	Entry   EntryRef
}

func (e *NoRevertScriptError) Error() string {
	return fmt.Sprintf("runway: change %s in package %q has no revert script", e.Entry, e.Package)
}
func (e *NoRevertScriptError) Is(t error) bool { return t == ErrNoRevertScript }

// UntrackedDatabaseError: history is empty, but the database already has
// tables, and Options.AllowExistingTables is off.
type UntrackedDatabaseError struct {
	Tables []string // a few of them
	More   int      // how many more there are
}

func (e *UntrackedDatabaseError) Error() string {
	list := strings.Join(e.Tables, ", ")
	if e.More > 0 {
		list += fmt.Sprintf(" and %d more", e.More)
	}
	return fmt.Sprintf("runway: the database has tables (%s) but no Runway history; if another tool migrated it, "+
		"baseline it instead, or set AllowExistingTables to apply anyway (every change would run)", list)
}
func (e *UntrackedDatabaseError) Is(t error) bool { return t == ErrUntrackedDatabase }

// UnverifiedDeployError: a change deployed, its verify failed, and it
// couldn't be reverted. Its history row is left 'running', so the next run
// stops with ResolveRequired until it's resolved.
type UnverifiedDeployError struct {
	Package string
	Change  EntryRef
	Verify  error // the verify's failure (a *StepFailedError, usually)
	Revert  error // the revert's failure; nil if there's no revert script
}

func (e *UnverifiedDeployError) Error() string {
	why := "it has no revert script"
	if e.Revert != nil {
		why = "reverting it failed too: " + e.Revert.Error()
	}
	return fmt.Sprintf("runway: %s: change %s deployed, but its verify failed (%v), and %s; check the database, then run `runway resolve`",
		e.Package, e.Change, e.Verify, why)
}
func (e *UnverifiedDeployError) Is(t error) bool { return t == ErrUnverifiedDeploy }
