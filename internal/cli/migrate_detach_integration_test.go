package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/verdict"
)

// Running a plain DETACH PARTITION a second time, after the first run
// detached the partition, exits 0 with already_detached in the JSON
// verdict and nothing executed, rather than failing on PostgreSQL's error
// that the table is not a partition.
func TestMigrateRerunOfADetachReportsThePartitionAlreadyDetached(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := createPartitionFixture(t, pool)

	run := func() (verdict.Verdict, int) {
		cmd := newMigrateCmd(url, fmt.Sprintf("ALTER TABLE %[1]s.p DETACH PARTITION %[1]s.p1", schema))
		cmd.JSON = true
		cmd.AllowDestructive = schema + ".p"
		var out strings.Builder
		code, _ := exitStatus(cmd.run(t.Context(), &out))
		var v verdict.Verdict
		require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
		return v, code
	}

	first, code := run()
	require.Equal(t, 0, code)
	require.Equal(t, verdict.OutcomeExecuted, first.Outcome)
	require.False(t, first.AlreadyDetached)

	second, code := run()
	assert.Equal(t, 0, code)
	assert.Equal(t, verdict.OutcomeExecuted, second.Outcome)
	assert.True(t, second.AlreadyDetached)
	assert.Empty(t, second.ExecutedSQL, "nothing ran")
}
