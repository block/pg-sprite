package cli

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/checkpoint"
)

// Each way the checkpoint table can be unreadable reports its own state,
// so the empty run list is read as "none ever ran" only for a missing
// table; any other error is the status command's to return, not a state.
func TestUnreadableCheckpointTableSortsEachCause(t *testing.T) {
	state, ok := unreadableCheckpointTable(fmt.Errorf("list unfinished rows: %w", checkpoint.ErrTableMissing))
	assert.True(t, ok)
	assert.Equal(t, checkpointTableAbsent, state)

	state, ok = unreadableCheckpointTable(fmt.Errorf("list unfinished rows: %w", checkpoint.ErrTableBehind))
	assert.True(t, ok)
	assert.Equal(t, checkpointTableOlderEngine, state)

	state, ok = unreadableCheckpointTable(fmt.Errorf("list unfinished rows: %w", &pgconn.PgError{Code: "42501"}))
	assert.True(t, ok)
	assert.Equal(t, checkpointTablePermissionDenied, state)

	// 57014 is query_canceled: a statement timeout is an error, not a state.
	_, ok = unreadableCheckpointTable(fmt.Errorf("list unfinished rows: %w", &pgconn.PgError{Code: "57014"}))
	assert.False(t, ok)
}
