package dbconn

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE codes the engine treats as transient. lock_not_available is the
// expected outcome of every bounded lock acquisition (the lock-queue
// mitigation), so it must be retryable by design.
const (
	codeLockNotAvailable     = "55P03"
	codeDeadlockDetected     = "40P01"
	codeSerializationFailure = "40001"
	classConnectionException = "08"
)

// Retryable reports whether err is transient: a bounded lock wait that timed
// out, a deadlock or serialization failure, or a connection-level error.
func Retryable(err error) bool {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case codeLockNotAvailable, codeDeadlockDetected, codeSerializationFailure:
			return true
		}
		return strings.HasPrefix(pgErr.Code, classConnectionException)
	}
	return pgconn.SafeToRetry(err)
}
