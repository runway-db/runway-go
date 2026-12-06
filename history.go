package runway

import (
	"context"
	"fmt"
)

// Row statuses in _runway_history.
const (
	StatusPending = "pending"
	StatusRunning = "running"
	StatusSuccess = "success"
	StatusFailed  = "failed"
)

// HistoryRow is one row of _runway_history (timestamps omitted).
type HistoryRow struct {
	ID       int64
	Package  string
	Entry    EntryRef
	Hash     string
	Status   string
	Reverted bool
	Baseline bool // recorded by Baseline, not run
}

// Applied reports whether the row counts as applied.
func (r HistoryRow) Applied() bool { return r.Status == StatusSuccess && !r.Reverted }

// History returns every row of _runway_history, ordered by id. It doesn't
// take the lock or create the tables.
func (m *Migrator) History(ctx context.Context) ([]HistoryRow, error) {
	rows, err := m.db.Query(ctx, `SELECT id, package, name, revision, type, hash, status,
  CASE WHEN reverted_at IS NULL THEN 0 ELSE 1 END,
  CASE WHEN baseline THEN 1 ELSE 0 END
FROM _runway_history ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HistoryRow
	for rows.Next() {
		var (
			r        HistoryRow
			typ      string
			rev      int64
			reverted int64
			baseline int64
		)
		if err := rows.Scan(&r.ID, &r.Package, &r.Entry.Name, &rev, &typ, &r.Hash, &r.Status, &reverted, &baseline); err != nil {
			return nil, err
		}
		r.Entry.Type, r.Entry.Revision = EntryType(typ), int(rev)
		r.Reverted, r.Baseline = reverted != 0, baseline != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// prepareHistory reads history, refuses interrupted runs and drops leftover
// pending rows. It returns the remaining rows.
func (m *Migrator) prepareHistory(ctx context.Context) ([]HistoryRow, error) {
	rows, err := m.History(ctx)
	if err != nil {
		return nil, fmt.Errorf("runway: reading history: %w", err)
	}
	kept := rows[:0]
	pending := false
	for _, r := range rows {
		switch r.Status {
		case StatusRunning:
			return nil, &ResolveRequiredError{Package: r.Package, Entry: r.Entry, RowID: r.ID}
		case StatusPending:
			pending = true
		default:
			kept = append(kept, r)
		}
	}
	if pending {
		if _, err := m.db.Exec(ctx, `DELETE FROM _runway_history WHERE status = 'pending'`); err != nil {
			return nil, fmt.Errorf("runway: clearing pending history rows: %w", err)
		}
	}
	return kept, nil
}

// appliedSet indexes applied rows by package and entry.
type appliedSet map[string]map[EntryRef]HistoryRow

func newAppliedSet(rows []HistoryRow) appliedSet {
	s := appliedSet{}
	for _, r := range rows {
		if !r.Applied() {
			continue
		}
		if s[r.Package] == nil {
			s[r.Package] = map[EntryRef]HistoryRow{}
		}
		s[r.Package][r.Entry] = r
	}
	return s
}

func (s appliedSet) has(pkg string, ref EntryRef) bool {
	_, ok := s[pkg][ref]
	return ok
}

func (s appliedSet) add(pkg string, r HistoryRow) {
	if s[pkg] == nil {
		s[pkg] = map[EntryRef]HistoryRow{}
	}
	s[pkg][r.Entry] = r
}
