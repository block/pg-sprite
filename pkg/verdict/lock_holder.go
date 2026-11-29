package verdict

import "time"

// LockHolder is the session that held a lock on a table through the whole
// of a step's wait outside the lock queue, so the step, or a copy-and-swap
// run's cutover, ended without requesting its own lock. It is the
// machine-readable twin of the holder the verdict's detail names, so a host
// can show who held the table without parsing prose. The holder's query text
// is never carried: it can hold row values.
type LockHolder struct {
	// PID is the holder's backend process ID.
	PID uint32 `json:"pid"`
	// Table is the schema-qualified table it held the lock on.
	Table string `json:"table"`
	// Held is how long the wait saw it holding the lock, which is at most
	// the wait itself; its transaction may have held it for far longer.
	Held time.Duration `json:"held_ns"`
	// State is the session's pg_stat_activity state, such as "idle in
	// transaction" or "active". It and the fields after it are absent when
	// the connected role cannot see that session, the session ended before
	// it was described, or the read that describes it failed.
	State string `json:"state,omitempty"`
	// ApplicationName is the session's application_name; also absent when
	// the client set none. Any client chooses its own, up to the server's
	// name length, so a host escapes it like other user text before it
	// renders it into markdown, a table cell, or a comment.
	ApplicationName string `json:"application_name,omitempty"`
	// TransactionAge is how long the session's transaction had been open.
	TransactionAge time.Duration `json:"transaction_age_ns,omitempty"`
	// QueryAge is how long ago the session's current or last query started.
	QueryAge time.Duration `json:"query_age_ns,omitempty"`
}
