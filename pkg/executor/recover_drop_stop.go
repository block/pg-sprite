package executor

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// concurrentDropInterruptedError is a recovery's DROP INDEX CONCURRENTLY
// that its context ended. Either the drop's backend was stopped and the
// index read back, invalid, under Index, or the stop or the read-back could
// not be shown (Stop says why), and Index is the name the drop ran against.
// It matches the cancellation it wraps, so the outcome code is the stop's
// own, and it names the statement that removes the index.
type concurrentDropInterruptedError struct {
	// Index is the quarantined index, schema-qualified and quoted.
	Index string
	// Stop is why the drop's backend could not be shown stopped, or the
	// index read back; nil when both were. It is not unwrapped, so it never
	// routes the outcome.
	Stop error
	err  error
}

func (e *concurrentDropInterruptedError) Error() string {
	if e.Stop != nil {
		return fmt.Sprintf("%v; the invalid index %s was not shown removed, and its drop may still be running: %v; once no DROP INDEX CONCURRENTLY of it runs, remove it with DROP INDEX CONCURRENTLY %s if it is still there, or run the recovery again, which drops it",
			e.err, e.Index, e.Stop, e.Index)
	}
	return fmt.Sprintf("%v; the invalid index stays as %s: remove it with DROP INDEX CONCURRENTLY %s, or run the recovery again, which drops it",
		e.err, e.Index, e.Index)
}

func (e *concurrentDropInterruptedError) Unwrap() error { return e.err }

// settleInterruptedDrop stops a DROP INDEX CONCURRENTLY whose context ended
// mid-statement and says what it left. The client gives up at once and asks
// the server to cancel the statement without waiting for it, so the drop's
// backend can still be running here. The drop is cancelled by its backend's
// pid, only while that backend still runs this drop, and awaited until it
// provably stopped; the entry is then read back by OID. One that is gone was
// dropped before the cancel reached it: it is reported dropped, and the
// stop is still returned, so the caller's cancellation keeps its own code
// and no later step runs on the ended context. One that remains is named as
// the catalog names it now.
//
// INV: LK-2 — this is one bounded step after the stop: it runs on q, the
// recovery's own idle session, detached from the ended context and capped
// at sessionCleanupTimeout, so a recovery whose drop its caller stops
// returns at most sessionCleanupTimeout after the stop, in caller-owned mode
// too, and leaves no drop of its own running. The drop's own session adds
// nothing to that: its context has ended, so its release closes it without
// a reset round trip (acquireSessionWithBudgets).
func settleInterruptedDrop(ctx context.Context, q querier, target indexTarget, entry invalidIndex, pid uint32, stopped error, elapsed time.Duration) (DroppedIndex, error) {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCleanupTimeout)
	defer cancel()
	name := quarantineName(entry.oid)
	ref := pgx.Identifier{target.schema, name}.Sanitize()
	out := &concurrentDropInterruptedError{Index: ref, err: stopped}
	if err := stopInterruptedDrop(settle, q, pid, "DROP INDEX CONCURRENTLY "+ref); err != nil {
		out.Stop = err
		return DroppedIndex{}, out
	}
	facts, found, err := relationByOID(settle, q, entry.oid)
	if err != nil {
		out.Stop = fmt.Errorf("read back %s after the stop: %w", ref, err)
		return DroppedIndex{}, out
	}
	if !found {
		return DroppedIndex{Schema: target.schema, Index: name, IndexOID: entry.oid, Duration: elapsed}, stopped
	}
	out.Index = pgx.Identifier{facts.schema, facts.name}.Sanitize()
	return DroppedIndex{}, out
}

// stopInterruptedDrop cancels backend pid while it still runs sql, and waits
// until it provably stopped, within ctx. Matching the statement as well as
// the pid means a pid the server has since given to another session is
// never cancelled.
func stopInterruptedDrop(ctx context.Context, q querier, pid uint32, sql string) error {
	rows, err := q.Query(ctx, `
		SELECT pg_catalog.pg_cancel_backend(a.pid)
		  FROM pg_catalog.pg_stat_activity a
		 WHERE a.pid OPERATOR(pg_catalog.=) $1
		   AND a.query OPERATOR(pg_catalog.=) $2
		   AND a.state OPERATOR(pg_catalog.=) 'active'`, int64(pid), sql)
	if err != nil {
		return fmt.Errorf("cancel the interrupted drop on backend %d: %w", pid, err)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("cancel the interrupted drop on backend %d: %w", pid, err)
	}
	if err := awaitBackendStopped(ctx, q, pid); err != nil {
		return fmt.Errorf("the interrupted drop on backend %d: %w", pid, err)
	}
	return nil
}
