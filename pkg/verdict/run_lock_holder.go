package verdict

// RunLockMode is how a session holds a run lock's key.
type RunLockMode string

const (
	// RunLockModeExclusive means the session took the key with
	// pg_advisory_lock(bigint) or pg_try_advisory_lock(bigint).
	RunLockModeExclusive RunLockMode = "exclusive"
	// RunLockModeShared means the session took the key with
	// pg_advisory_lock_shared(bigint) or pg_try_advisory_lock_shared(bigint).
	RunLockModeShared RunLockMode = "shared"
)

// RunLockHolder is one session that held the caller-named run lock when a
// run was refused with reason run-lock-held. It is the machine-readable twin
// of the holders the detail names, so a host can show who held the key
// without parsing prose.
type RunLockHolder struct {
	// PID is the holder's backend process ID; zero for a prepared
	// transaction, which holds a lock without a backend.
	PID uint32 `json:"pid"`
	// ApplicationName is the holder's application_name; absent when the
	// client set none or the connected role cannot see the session. Any
	// client chooses its own, so a host escapes it like other user text.
	ApplicationName string `json:"application_name,omitempty"`
	// Mode is whether the holder held the key exclusively or shared.
	Mode RunLockMode `json:"mode"`
}
