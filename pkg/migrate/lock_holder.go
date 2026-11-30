package migrate

import (
	"errors"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/verdict"
)

// lockHolder is the verdict's record of the session that held the table
// through a wait outside the lock queue, read from the
// *executor.LingeringHolderError in err's chain — a native step's wait or a
// copy-and-swap cutover's alike. It is nil when err carries none.
func lockHolder(err error) *verdict.LockHolder {
	holderErr, ok := errors.AsType[*executor.LingeringHolderError](err)
	if !ok {
		return nil
	}
	return &verdict.LockHolder{
		PID:             holderErr.PID,
		Table:           holderErr.Table,
		Held:            holderErr.Watched,
		State:           holderErr.State,
		ApplicationName: holderErr.ApplicationName,
		TransactionAge:  holderErr.TransactionAge,
		QueryAge:        holderErr.QueryAge,
	}
}
