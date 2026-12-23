package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A partitioned index created directly on events_2027, a partitioned table
// below events, is attached to no index above it, and ALTER COLUMN TYPE on
// events rebuilds it all the same. The retype finds it below the root,
// copies its two leaves, and carries it across, so it comes back valid and
// still attached to nothing.
func TestRetypePartitionedColumnCarriesAPartitionedIndexBelowTheRoot(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			DROP INDEX %[1]s.events_code_day_key;
			CREATE INDEX events_2027_code_idx ON %[1]s.events_2027 (code)`)

		rep, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)
		require.NoError(t, err)

		assert.Equal(t, []RetypedPartitionedIndex{{Schema: f.schema, Index: "events_2027_code_idx", Copies: 2, CopiesBuilt: 2}}, rep.Indexes)
		assert.Equal(t, "character varying(20)", f.columnTypeOf(t, "events", "code"))
		carried := f.retypeIndexes(t, "events_2027")["events_2027_code_idx"]
		assert.True(t, carried.valid)
		assert.Empty(t, carried.attachedTo)
	})
}
