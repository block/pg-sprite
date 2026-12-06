package migrate_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/migrate"
)

// Only the plain DROP INDEX of one index has the proven drop's shape. Every
// other index drop keeps the gate's refusal whatever the catalog says, so a
// caller that asks before gating does not route it to the proven drop.
func TestRunsUnfinishedPartitionedIndexDropNamesOnlyThePlainDropOfOneIndex(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{name: "the plain drop of one index", sql: `DROP INDEX app.events_region_ref_key`, want: true},
		{name: "the concurrent drop", sql: `DROP INDEX CONCURRENTLY app.events_region_ref_key`, want: false},
		{name: "a cascading drop", sql: `DROP INDEX app.events_region_ref_key CASCADE`, want: false},
		{name: "a drop of two indexes", sql: `DROP INDEX app.events_region_ref_key, app.events_ref_idx`, want: false},
		{name: "a REINDEX", sql: `REINDEX INDEX app.events_region_ref_key`, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, migrate.RunsUnfinishedPartitionedIndexDrop(parseOne(t, tc.sql)))
		})
	}
}
