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
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An ADD COLUMN with an inline CHECK would validate the check against every
// row under the ADD COLUMN's ACCESS EXCLUSIVE lock. migrate --alter runs it
// as the column added alone (a fast default), the check added NOT VALID,
// and an online VALIDATE. The dry run plans those three steps, the apply
// runs exactly them, and the table ends with the column, its default on
// every row, and a validated check under the name PostgreSQL gives an
// unnamed inline check: the table, the one column it reads, and "check".
func TestMigrateAddsAColumnWithAnInlineCheckOnline(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	defer pool.Close()
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.tickets (
			id    bigint PRIMARY KEY,
			title text NOT NULL
		);
		INSERT INTO %[1]s.tickets SELECT g, 'ticket ' || g FROM generate_series(1, 200) g`, schema))
	require.NoError(t, err)

	cmd := newMigrateCmd(url, fmt.Sprintf(`ALTER TABLE %s.tickets
		ADD COLUMN status text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'reviewed'))`, schema))
	cmd.DryRun = true
	cmd.JSON = true
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report))
	require.Len(t, report.Statements, 1)
	planned := report.Statements[0]
	assert.Equal(t, router.DispositionExecute, planned.Disposition)
	assert.Equal(t, planner.ExecutionAutocommit, planned.Execution)
	assert.Equal(t, []string{
		fmt.Sprintf("ALTER TABLE %s.tickets ADD COLUMN status text NOT NULL DEFAULT 'new'", schema),
		fmt.Sprintf("ALTER TABLE %s.tickets ADD CONSTRAINT tickets_status_check CHECK (status IN ('new', 'reviewed')) NOT VALID", schema),
		fmt.Sprintf("ALTER TABLE %s.tickets VALIDATE CONSTRAINT tickets_status_check", schema),
	}, planned.ExecSQL)

	cmd.DryRun = false
	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	assert.Equal(t, planned.ExecSQL, v.ExecutedSQL, "the apply runs the steps the dry run planned")

	var validated bool
	var def string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT convalidated, pg_get_constraintdef(oid)
		FROM pg_constraint
		WHERE conrelid = ($1 || '.tickets')::regclass
		AND conname = 'tickets_status_check'`, schema).Scan(&validated, &def))
	assert.True(t, validated, "the VALIDATE step validated the check")
	assert.Equal(t, "CHECK ((status = ANY (ARRAY['new'::text, 'reviewed'::text])))", def)

	var newRows int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`
		SELECT count(*) FROM %s.tickets WHERE status = 'new'`, schema)).Scan(&newRows))
	assert.Equal(t, 200, newRows, "every existing row reads the column's default")
}
