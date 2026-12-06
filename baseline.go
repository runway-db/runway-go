package runway

import (
	"context"
	"fmt"
	"slices"
)

// Baseline records entries as applied without running their deploy steps,
// for a database another tool (e.g. Sqitch) already brought up to target.
// Scope and validation are as for ApplyTo; entries already applied are
// skipped. Unless Options.SkipBaselineVerify is set, the verify steps of
// the end points among the changes to record run first (see endPoints), and
// any failure stops with VerifyFailed before anything is recorded.
func (m *Migrator) Baseline(ctx context.Context, pkgs []*Package, target Target) (res *Result, err error) {
	res = &Result{}
	r, err := m.begin(ctx, pkgs, &target, res)
	if err != nil {
		return res, err
	}
	defer func() {
		if rerr := r.lock.release(ctx); rerr != nil && err == nil {
			err = rerr
		}
	}()

	entries := r.unapplied(&target)
	if !m.opts.SkipBaselineVerify {
		for _, p := range endPoints(entries) {
			if p.e.verify == nil {
				continue
			}
			if verr := m.runScript(ctx, p.ep, p.e, ScriptVerify, p.e.verify); verr != nil {
				m.rollback(ctx)
				return res, &VerifyFailedError{Failures: []error{verr}}
			}
		}
	}

	if err := r.lock.heartbeat(ctx); err != nil {
		return res, err
	}
	for _, p := range entries {
		if _, err := m.db.Exec(ctx, `INSERT INTO _runway_history
  (package, name, revision, type, hash, revert_hash, status, runner, baseline, started_at, finished_at, execution_time_ms)
VALUES (?, ?, ?, ?, ?, ?, 'success', ?, TRUE, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 0)`,
			p.ep.pkg.Name, p.e.Name, p.e.Revision, string(p.e.Type), p.e.hash, p.e.revertHash, m.opts.Runner); err != nil {
			return res, fmt.Errorf("runway: recording baseline of %s: %w", p.e.EntryRef, err)
		}
		res.Applied = append(res.Applied, AppliedEntry{Package: p.ep.pkg.Name, Entry: p.e.EntryRef})
	}
	return res, nil
}

// endPoints returns the collected changes that no other collected change
// comes after, following requires transitively within each package, in
// order. A later change may legitimately undo what an earlier change's
// verify checks (a renamed column), so only end points are verified. If
// any collected change doesn't record its requires (runway 0.1.x), every
// collected change is returned.
func endPoints(collected []*pendingEntry) []*pendingEntry {
	var changes []*pendingEntry
	for _, p := range collected {
		if p.e.Type != EntryChange {
			continue
		}
		if !p.e.requiresKnown {
			return collected
		}
		changes = append(changes, p)
	}
	before := map[*entry]bool{} // collected changes some other collected change comes after
	for _, p := range changes {
		seen := map[EntryRef]bool{}
		stack := slices.Clone(p.e.requires)
		for len(stack) > 0 {
			ref := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[ref] {
				continue
			}
			seen[ref] = true
			if e := p.ep.byRef[ref]; e != nil {
				before[e] = true
				stack = append(stack, e.requires...)
			}
		}
	}
	var out []*pendingEntry
	for _, p := range changes {
		if !before[p.e] {
			out = append(out, p)
		}
	}
	return out
}
