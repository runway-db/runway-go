package runway

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// Revert reverts every applied entry of the named package, newest first.
// pkgs must include that package, and should include every package that
// depends on it (dependents with applied rows block the revert).
func (m *Migrator) Revert(ctx context.Context, pkgs []*Package, pkg string) (*Result, error) {
	return m.revert(ctx, pkgs, pkg, nil)
}

// RevertTo reverts the named package's entries applied after target, newest
// first. target itself stays applied.
func (m *Migrator) RevertTo(ctx context.Context, pkgs []*Package, pkg string, target EntryRef) (*Result, error) {
	return m.revert(ctx, pkgs, pkg, &target)
}

func (m *Migrator) revert(ctx context.Context, pkgs []*Package, name string, target *EntryRef) (res *Result, err error) {
	res = &Result{}
	byName, err := loadEngines(pkgs, m.db.Engine())
	if err != nil {
		return res, err
	}
	ep, ok := byName[name]
	if !ok {
		return res, &TargetNotFoundError{Package: name}
	}
	if target != nil {
		t := ep.resolve(*target)
		target = &t
	}
	if ep.vars, err = ep.pkg.resolveVars(m.opts.Vars); err != nil {
		return res, err
	}

	l, err := m.setup(ctx, res)
	if err != nil {
		return res, err
	}
	defer func() {
		if rerr := l.release(ctx); rerr != nil && err == nil {
			err = rerr
		}
	}()

	history, err := m.prepareHistory(ctx)
	if err != nil {
		return res, err
	}
	applied := newAppliedSet(history)

	var blocked []string
	for _, d := range dependentsOf(name, byName) {
		if len(applied[d]) > 0 {
			blocked = append(blocked, d)
		}
	}
	if len(blocked) > 0 {
		return res, &RevertBlockedByDependentsError{Package: name, Dependents: blocked}
	}

	// This package's applied rows, newest first, stopping at the target.
	var rows []HistoryRow
	found := target == nil
	for _, r := range slices.Backward(history) {
		if r.Package != name || !r.Applied() {
			continue
		}
		if target != nil && r.Entry == *target {
			found = true
			break
		}
		rows = append(rows, r)
	}
	if !found {
		return res, &TargetNotFoundError{Package: name, Entry: target, Reason: "it is not applied"}
	}

	// Check every row before reverting any, so a revert never stops halfway
	// on something that was knowable up front.
	entries := make([]*entry, len(rows))
	var ahead []EntryRef
	for i, r := range rows {
		e, ok := ep.byRef[r.Entry]
		if !ok {
			ahead = append(ahead, r.Entry)
			continue
		}
		if e.hash != r.Hash {
			return res, &HashMismatchError{Package: name, Entry: e.EntryRef, Released: e.released, AppliedHash: r.Hash, PackageHash: e.hash}
		}
		if e.Type == EntryChange && !e.hasRevert {
			return res, &NoRevertScriptError{Package: name, Entry: e.EntryRef}
		}
		entries[i] = e
	}
	if len(ahead) > 0 {
		return res, &DatabaseAheadError{Package: name, Entries: ahead}
	}

	for i, r := range rows {
		e := entries[i]
		if err := l.heartbeat(ctx); err != nil {
			return res, err
		}
		start := time.Now()
		if e.Type == EntryChange {
			m.log.Info("reverting change", "package", name, "change", e.EntryRef.String())
			if err := m.runScript(ctx, ep, e, ScriptRevert, e.revert); err != nil {
				m.rollback(ctx)
				return res, err
			}
		}
		if _, err := m.db.Exec(ctx, `UPDATE _runway_history SET reverted_at = CURRENT_TIMESTAMP WHERE id = ?`, r.ID); err != nil {
			return res, fmt.Errorf("runway: recording revert of %s: %w", e.EntryRef, err)
		}
		res.Applied = append(res.Applied, AppliedEntry{Package: name, Entry: e.EntryRef, Duration: time.Since(start)})
	}
	return res, nil
}
