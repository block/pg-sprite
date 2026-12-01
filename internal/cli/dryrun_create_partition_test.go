package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/verdict"
)

// The dry run does not plan the online create of a partition yet, so a
// CREATE TABLE ... PARTITION OF the apply would run is refused, without a
// connection, rather than reported as the declarative front door's
// statement or as a plan the apply would not follow.
func TestDryRunRefusesTheOnlineCreateOfAPartition(t *testing.T) {
	cmd := newMigrateCmd("postgres://pgsprite@127.0.0.1:1/none", `CREATE TABLE app.events_2027
		PARTITION OF app.events
		FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
	cmd.DryRun = true

	v, err := runMigrate(t, cmd)
	require.Error(t, err, "a refusal exits with the refusal code")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
}
