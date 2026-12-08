package runway

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"time"
)

// Apply applies every pending entry of pkgs, dependencies first, then
// re-verifies.
func (m *Migrator) Apply(ctx context.Context, pkgs []*Package) (*Result, error) {
	return m.apply(ctx, pkgs, nil)
}

// ApplyTo applies pkgs up to and including target (see Target).
func (m *Migrator) ApplyTo(ctx context.Context, pkgs []*Package, target Target) (*Result, error) {
	return m.apply(ctx, pkgs, &target)
}

type pendingEntry struct {
	ep  *enginePackage
	e   *entry
	row int64
}

// run is the state shared by apply and baseline once setup and validation
// have passed: the lock is held, and history agrees with the packages.
type run struct {
	lock    *lock
	ordered []*enginePackage // packages in scope, dependencies first
	history []HistoryRow
	applied appliedSet
}

// begin validates packages, resolves variables, takes the lock and checks
// history. On success the caller must release r.lock.
func (m *Migrator) begin(ctx context.Context, pkgs []*Package, target *Target, res *Result) (*run, error) {
	// Package validation needs no database, so do it before taking the lock.
	ordered, byName, err := loadAll(pkgs, m.db.Engine())
	if err != nil {
		return nil, err
	}
	if target != nil {
		ep, ok := byName[target.Package]
		if !ok {
			return nil, &TargetNotFoundError{Package: target.Package}
		}
		target.Entry = ep.resolve(target.Entry)
		if _, ok := ep.byRef[target.Entry]; !ok {
			ref := target.Entry
			return nil, &TargetNotFoundError{Package: target.Package, Entry: &ref}
		}
		// Only the target package and its transitive dependencies take part;
		// other packages aren't touched, even if they sort earlier.
		deps := dependenciesOf(target.Package, byName)
		ordered = slices.DeleteFunc(ordered, func(o *enginePackage) bool {
			return o != ep && !slices.Contains(deps, o.pkg.Name)
		})
	}
	// Variables, for packages in scope only.
	for _, ep := range ordered {
		if ep.vars, err = ep.pkg.resolveVars(m.opts.Vars); err != nil {
			return nil, err
		}
	}

	l, err := m.setup(ctx, res)
	if err != nil {
		return nil, err
	}
	r := &run{lock: l, ordered: ordered}
	if err := m.checkHistory(ctx, r, res); err != nil {
		_ = l.release(ctx)
		return nil, err
	}
	return r, nil
}

func (m *Migrator) checkHistory(ctx context.Context, r *run, res *Result) error {
	history, err := m.prepareHistory(ctx)
	if err != nil {
		return err
	}
	r.history, r.applied = history, newAppliedSet(history)

	// Compare history with each package's sequence.
	for _, ep := range r.ordered {
		var ahead []EntryRef
		for _, h := range history {
			if h.Package != ep.pkg.Name || !h.Applied() {
				continue
			}
			e, ok := ep.byRef[h.Entry]
			if !ok {
				ahead = append(ahead, h.Entry)
				continue
			}
			if e.hash != h.Hash {
				return &HashMismatchError{Package: ep.pkg.Name, Entry: e.EntryRef, Released: e.released, AppliedHash: h.Hash, PackageHash: e.hash}
			}
		}
		if len(ahead) > 0 {
			return &DatabaseAheadError{Package: ep.pkg.Name, Entries: ahead}
		}
	}

	// Development packages heading to a database with a plan applied.
	if m.opts.DevPackagePolicy == DevPackageAllow {
		return nil
	}
	var dev []string
	for _, ep := range r.ordered {
		if !ep.pkg.Release {
			dev = append(dev, ep.pkg.Name)
		}
	}
	planApplied := slices.ContainsFunc(history, func(h HistoryRow) bool { return h.Applied() && h.Entry.Type == EntryPlan })
	if len(dev) > 0 && planApplied {
		if m.opts.DevPackagePolicy == DevPackageRefuse {
			return &DevPackageRefusedError{Packages: dev}
		}
		res.warn(m.log, "applying development packages %v to a database that has a released plan applied", dev)
	}
	return nil
}

// unapplied lists the entries in scope that aren't applied, in package then
// sequence order, stopping after the target.
func (r *run) unapplied(target *Target) []*pendingEntry {
	var out []*pendingEntry
	for _, ep := range r.ordered {
		for _, e := range ep.sequence {
			if !r.applied.has(ep.pkg.Name, e.EntryRef) {
				out = append(out, &pendingEntry{ep: ep, e: e})
			}
			if target != nil && ep.pkg.Name == target.Package && e.EntryRef == target.Entry {
				return out
			}
		}
	}
	return out
}

func (m *Migrator) apply(ctx context.Context, pkgs []*Package, target *Target) (res *Result, err error) {
	res = &Result{}
	r, err := m.begin(ctx, pkgs, target, res)
	if err != nil {
		return res, err
	}
	defer func() {
		if rerr := r.lock.release(ctx); rerr != nil && err == nil {
			err = rerr
		}
	}()
	if err := m.checkUntracked(ctx, r); err != nil {
		return res, err
	}

	pending := r.unapplied(target)
	for _, p := range pending {
		if p.row, err = m.insertPending(ctx, p); err != nil {
			return res, fmt.Errorf("runway: recording pending entries: %w", err)
		}
	}

	for _, p := range pending {
		if err := r.lock.heartbeat(ctx); err != nil {
			return res, err
		}
		d, err := m.runEntry(ctx, p)
		if err != nil {
			return res, err
		}
		res.Applied = append(res.Applied, AppliedEntry{Package: p.ep.pkg.Name, Entry: p.e.EntryRef, Duration: d})
		r.applied.add(p.ep.pkg.Name, HistoryRow{ID: p.row, Package: p.ep.pkg.Name, Entry: p.e.EntryRef, Hash: p.e.hash, Status: StatusSuccess})
	}

	if err := m.reverify(ctx, r.ordered, r.applied, res); err != nil {
		return res, err
	}
	return res, nil
}

func (m *Migrator) insertPending(ctx context.Context, p *pendingEntry) (int64, error) {
	rows, err := m.db.Query(ctx, `INSERT INTO _runway_history (package, name, revision, type, hash, revert_hash, status, runner)
VALUES (?, ?, ?, ?, ?, ?, 'pending', ?) RETURNING id`,
		p.ep.pkg.Name, p.e.Name, p.e.Revision, string(p.e.Type), p.e.hash, p.e.revertHash, m.opts.Runner)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var id int64
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, errors.New("INSERT … RETURNING id returned no row")
	}
	if err := rows.Scan(&id); err != nil {
		return 0, err
	}
	return id, rows.Err()
}

// runEntry runs one pending entry and records its outcome.
func (m *Migrator) runEntry(ctx context.Context, p *pendingEntry) (time.Duration, error) {
	if _, err := m.db.Exec(ctx, `UPDATE _runway_history SET status = 'running', started_at = CURRENT_TIMESTAMP WHERE id = ?`, p.row); err != nil {
		return 0, err
	}
	start := time.Now()
	var runErr error
	recorded := "" // the error to record, if not runErr's message
	if p.e.Type == EntryChange {
		m.log.Info("applying change", "package", p.ep.pkg.Name, "change", p.e.EntryRef.String())
		runErr = m.runScript(ctx, p.ep, p.e, ScriptDeploy, p.e.deploy)
		if runErr == nil && p.e.verify != nil {
			if verr := m.runScript(ctx, p.ep, p.e, ScriptVerify, p.e.verify); verr != nil {
				// The deploy has committed: undo it, so the next run can
				// deploy the change again.
				m.rollback(ctx)
				runErr = verr
				if !p.e.hasRevert {
					return m.unverified(ctx, p, start, &UnverifiedDeployError{Package: p.ep.pkg.Name, Change: p.e.EntryRef, Verify: verr})
				}
				m.log.Warn("verify failed after deploy; reverting", "package", p.ep.pkg.Name, "change", p.e.EntryRef.String(), "error", verr)
				if rerr := m.runScript(ctx, p.ep, p.e, ScriptRevert, p.e.revert); rerr != nil {
					m.rollback(ctx)
					return m.unverified(ctx, p, start, &UnverifiedDeployError{Package: p.ep.pkg.Name, Change: p.e.EntryRef, Verify: verr, Revert: rerr})
				}
				recorded = verr.Error() + "; the deploy was reverted"
			}
		}
	}
	d := time.Since(start)
	if runErr != nil {
		m.rollback(ctx)
		if recorded == "" {
			recorded = runErr.Error()
		}
		if _, err := m.db.Exec(ctx, `UPDATE _runway_history SET status = 'failed', finished_at = CURRENT_TIMESTAMP, execution_time_ms = ?, error = ? WHERE id = ?`,
			d.Milliseconds(), recorded, p.row); err != nil {
			return d, errors.Join(runErr, fmt.Errorf("runway: recording failure: %w", err))
		}
		return d, runErr
	}
	if _, err := m.db.Exec(ctx, `UPDATE _runway_history SET status = 'success', finished_at = CURRENT_TIMESTAMP, execution_time_ms = ? WHERE id = ?`,
		d.Milliseconds(), p.row); err != nil {
		return d, err
	}
	return d, nil
}

// checkUntracked refuses a database with tables but no history, unless
// AllowExistingTables is set. Baseline doesn't check: it's how such a
// database gets its history.
func (m *Migrator) checkUntracked(ctx context.Context, r *run) error {
	if m.opts.AllowExistingTables || len(r.history) > 0 {
		return nil
	}
	tables, err := m.db.Tables(ctx)
	if err != nil {
		return fmt.Errorf("runway: listing tables: %w", err)
	}
	if len(tables) == 0 {
		return nil
	}
	const show = 5
	if len(tables) > show {
		return &UntrackedDatabaseError{Tables: tables[:show], More: len(tables) - show}
	}
	return &UntrackedDatabaseError{Tables: tables}
}

// unverified leaves a deployed change whose verify failed, and which
// couldn't be reverted, in status 'running' for `runway resolve`.
func (m *Migrator) unverified(ctx context.Context, p *pendingEntry, start time.Time, uerr *UnverifiedDeployError) (time.Duration, error) {
	d := time.Since(start)
	if _, err := m.db.Exec(ctx, `UPDATE _runway_history SET status = 'running', finished_at = CURRENT_TIMESTAMP, execution_time_ms = ?, error = ? WHERE id = ?`,
		d.Milliseconds(), uerr.Error(), p.row); err != nil {
		return d, errors.Join(uerr, fmt.Errorf("runway: recording failure: %w", err))
	}
	return d, uerr
}

// reverify runs the verify steps of every applied verify_after change.
func (m *Migrator) reverify(ctx context.Context, ordered []*enginePackage, applied appliedSet, res *Result) (err error) {
	type job struct {
		ep *enginePackage
		e  *entry
	}
	var jobs []job
	for _, ep := range ordered {
		for _, ref := range ep.verifyAfter {
			e := ep.byRef[Change(ref.Name, ref.Revision)]
			if e.verify != nil && applied.has(ep.pkg.Name, e.EntryRef) {
				jobs = append(jobs, job{ep, e})
			}
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	restore, err := m.db.SetStatementTimeout(ctx, m.opts.VerifyStatementTimeout)
	if err != nil {
		return fmt.Errorf("runway: setting verify statement timeout: %w", err)
	}
	defer func() {
		m.rollback(ctx)
		if rerr := restore(context.WithoutCancel(ctx)); rerr != nil && err == nil {
			err = fmt.Errorf("runway: restoring statement timeout: %w", rerr)
		}
	}()
	var failures []error
	for _, j := range jobs {
		if verr := m.runScript(ctx, j.ep, j.e, ScriptVerify, j.e.verify); verr != nil {
			m.rollback(ctx)
			if ctx.Err() != nil {
				return verr
			}
			failures = append(failures, verr)
		}
	}
	if len(failures) == 0 {
		return nil
	}
	if m.opts.VerifyFailurePolicy == VerifyError {
		return &VerifyFailedError{Failures: failures}
	}
	for _, f := range failures {
		res.warn(m.log, "re-verify failed: %v", f)
	}
	res.VerifyFailures = failures
	return nil
}

// runScript runs steps over the connection, then checks that no transaction
// was left open.
func (m *Migrator) runScript(ctx context.Context, ep *enginePackage, e *entry, script Script, steps []Step) error {
	fail := func(i int, st Step, err error) error {
		return &StepFailedError{Package: ep.pkg.Name, Change: e.Name, Revision: e.Revision, Script: script, StepIndex: i, Source: st.Source, Err: err}
	}
	for i, st := range steps {
		if st.Copy != nil {
			f, err := ep.pkg.fsys.Open(path.Join(e.dir, st.Copy.File))
			if err != nil {
				return fail(i, st, err)
			}
			err = m.db.Copy(ctx, st.Copy, f)
			f.Close()
			if err != nil {
				return fail(i, st, err)
			}
			continue
		}
		sql, err := st.SQL.Render(ep.vars, m.db)
		if err != nil {
			return fail(i, st, err)
		}
		if err := m.db.ExecScript(ctx, sql); err != nil {
			return fail(i, st, err)
		}
	}
	open, err := m.db.InTransaction(ctx)
	if err != nil {
		return fmt.Errorf("runway: checking transaction state after %s@%d %s: %w", e.Name, e.Revision, script, err)
	}
	if open {
		m.rollback(ctx)
		return &TransactionLeftOpenError{Package: ep.pkg.Name, Change: e.Name, Revision: e.Revision, Script: script}
	}
	return nil
}

// rollback ends whatever transaction a failed script left open, ignoring errors.
func (m *Migrator) rollback(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = m.db.ExecScript(ctx, "ROLLBACK")
}
