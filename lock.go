package runway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"time"
)

// lock is the run-wide lock: the _runway_lock row plus, where the engine has
// one, the session lock.
type lock struct {
	m           *Migrator
	token       string
	sessionLock bool
}

const (
	backoffStart = 50 * time.Millisecond
	backoffMax   = 2 * time.Second
)

// setup runs the setup phase: session lock, tables, lock row.
func (m *Migrator) setup(ctx context.Context, res *Result) (*lock, error) {
	var tok [16]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return nil, err
	}
	l := &lock{m: m, token: hex.EncodeToString(tok[:])}
	deadline := time.Now().Add(m.opts.LockTimeout)

	// 1. Session lock first: it also serializes CREATE TABLE IF NOT EXISTS.
	if err := retry(ctx, deadline, func() (bool, error) {
		supported, acquired, err := m.db.TrySessionLock(ctx)
		if err != nil {
			return false, err
		}
		l.sessionLock = supported
		return !supported || acquired, nil
	}); err != nil {
		if errors.Is(err, errTimedOut) {
			owner, _ := m.db.LockOwner(ctx) // tables may not exist yet
			return nil, &LockHeldError{Owner: owner, Timeout: m.opts.LockTimeout}
		}
		return nil, err
	}

	// 2. Tables. On SQLite, a concurrent creator can make this fail once.
	if err := m.db.CreateTables(ctx, func(msg string) { res.warn(m.log, "%s", msg) }); err != nil {
		if l.sessionLock {
			l.releaseSession(ctx)
			return nil, err
		}
		if err = m.db.CreateTables(ctx, func(msg string) { res.warn(m.log, "%s", msg) }); err != nil {
			return nil, err
		}
	}

	// 3. Lock row.
	host, _ := os.Hostname()
	insert := func() error {
		_, err := m.db.Exec(ctx, `INSERT INTO _runway_lock (id, token, owner_host, owner_pid, runner, acquired_at, heartbeat_at)
VALUES (1, ?, ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, l.token, host, os.Getpid(), m.opts.Runner)
		return err
	}
	if l.sessionLock {
		// Holding the session lock means any existing row is stale.
		owner, err := m.db.LockOwner(ctx)
		if err == nil && owner != nil {
			res.warn(m.log, "removing stale runway lock left by %s (pid %d, %s), acquired at %s", owner.Host, owner.PID, owner.Runner, owner.AcquiredAt)
			_, err = m.db.Exec(ctx, `DELETE FROM _runway_lock WHERE id = 1`)
		}
		if err == nil {
			err = insert()
		}
		if err != nil {
			l.releaseSession(ctx)
			return nil, err
		}
		return l, nil
	}
	err := retry(ctx, deadline, func() (bool, error) {
		err := insert()
		if err != nil && m.db.IsLockConflict(err) {
			return false, nil
		}
		return err == nil, err
	})
	if errors.Is(err, errTimedOut) {
		owner, _ := m.db.LockOwner(ctx)
		return nil, &LockHeldError{Owner: owner, Timeout: m.opts.LockTimeout}
	}
	if err != nil {
		return nil, err
	}
	return l, nil
}

var errTimedOut = errors.New("timed out")

// retry calls try with exponential backoff until it reports done, errors, or
// the deadline passes (errTimedOut).
func retry(ctx context.Context, deadline time.Time, try func() (bool, error)) error {
	wait := backoffStart
	for {
		done, err := try()
		if err != nil || done {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return errTimedOut
		}
		t := time.NewTimer(min(wait, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		wait = min(wait*2, backoffMax)
	}
}

// heartbeat refreshes the lock row, failing with LockLost if it's gone.
func (l *lock) heartbeat(ctx context.Context) error {
	n, err := l.m.db.Exec(ctx, `UPDATE _runway_lock SET heartbeat_at = CURRENT_TIMESTAMP WHERE id = 1 AND token = ?`, l.token)
	if err != nil {
		return err
	}
	if n == 0 {
		return &LockLostError{Token: l.token}
	}
	return nil
}

// release drops the lock row and session lock. It runs even if ctx is done.
func (l *lock) release(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	n, err := l.m.db.Exec(ctx, `DELETE FROM _runway_lock WHERE id = 1 AND token = ?`, l.token)
	if err == nil && n == 0 {
		err = &LockLostError{Token: l.token}
	}
	if l.sessionLock {
		err = errors.Join(err, l.m.db.ReleaseSessionLock(ctx))
	}
	return err
}

func (l *lock) releaseSession(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = l.m.db.ReleaseSessionLock(ctx)
}
