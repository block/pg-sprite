package preflight_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// A column of an enum type the same change creates is proved against that
// type: both add-column probes create it, labels and all, in their own
// temporary schema, so adding the column with a label as its default is
// proven in place, and adding it NOT NULL with no default fills existing
// rows with NULL. The type never reaches the live schema, and without it
// listed the probe fails on the missing type.
func TestAddColumnProbesUseAnEnumTypeTheSameChangeCreates(t *testing.T) {
	f := newRewriteFixture(t)
	file, err := statement.ParseDesiredFile("CREATE TYPE order_status AS ENUM ('new', 'o''clock');")
	require.NoError(t, err)
	status, ok := file.EnumType()
	require.True(t, ok, "the file declares an enum type")

	withDefault := fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN status order_status DEFAULT 'o''clock'", f.schema)
	_, err = preflight.AddColumnRewrites(t.Context(), f.pool, f.schema, "t", withDefault)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `type "order_status" does not exist`)

	proofs, err := preflight.AddColumnRewrites(t.Context(), f.pool, f.schema, "t", withDefault, status)
	require.NoError(t, err)
	assert.Equal(t, map[string]statement.AddColumnProof{"status": statement.AddColumnInPlace}, proofs)

	required := fmt.Sprintf("ALTER TABLE %s.t ADD COLUMN status order_status NOT NULL", f.schema)
	fills, err := preflight.AddColumnFillsNull(t.Context(), f.pool, f.schema, "t", required, []string{"status"}, status)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"status": true}, fills)

	var exists bool
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT to_regtype($1) IS NOT NULL", f.schema+".order_status").Scan(&exists))
	assert.False(t, exists, "a probe never creates the type on the live schema")
}
