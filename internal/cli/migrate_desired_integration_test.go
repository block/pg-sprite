package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func desiredFixture(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.documents (
 id int PRIMARY KEY,
 owner_id int NOT NULL
 );`, schema))
	require.NoError(t, err)
	return url, schema, pool
}

func TestMigrateDesiredRLSAppliesAndConverges(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
 id int PRIMARY KEY,
 owner_id int NOT NULL
 );
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 7);`)
	var out strings.Builder
	cmd.DryRun = true
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var preview verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &preview))
	assert.Equal(t, verdict.ClassCapabilityBoundary, preview.Class)
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.False(t, before.RowSecurity.Enabled, "preview must not change access")
	cmd.DryRun = false
	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	// ENABLE and the new policy; FORCE is already off, so it is left alone.
	require.Len(t, v.ExecutedSQL, 2)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.True(t, after.RowSecurity.Enabled)
	require.Len(t, after.RowSecurity.Policies, 1)
	assert.Equal(t, "readers", after.RowSecurity.Policies[0].Name)
	assert.Equal(t, "(owner_id = 7)", *after.RowSecurity.Policies[0].Using)
	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	v = verdict.Verdict{}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Empty(t, v.ExecutedSQL)
}

func TestMigrateDesiredRLSRefusesMixedChanges(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
 id int PRIMARY KEY,
 owner_id int NOT NULL,
 body text
 );
 ALTER TABLE documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON documents FOR SELECT USING (owner_id = 7);`)
	var out strings.Builder
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Empty(t, v.Code)
	assert.Empty(t, v.ExecutedSQL)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestMigrateDesiredTableAddsColumn(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.documents ENABLE ROW LEVEL SECURITY;
 CREATE POLICY readers ON %s.documents FOR SELECT USING (owner_id = 7);`, schema, schema))
	require.NoError(t, err)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
 id int PRIMARY KEY,
 owner_id int NOT NULL,
 body text
 );`)
	var out strings.Builder
	cmd.DryRun = true
	require.NoError(t, cmd.run(t.Context(), &out))
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Len(t, before.Columns, 2)
	cmd.DryRun = false
	out.Reset()
	require.NoError(t, cmd.run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome)
	require.Len(t, result.Verdicts, 1)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	require.Len(t, after.Columns, 3)
	assert.Equal(t, "body", after.Columns[2].Name)
	assert.Equal(t, before.RowSecurity, after.RowSecurity, "table-only files leave policies separately managed")
}

func TestMigrateDesiredTableRefusesDestructiveChange(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
 id int PRIMARY KEY
 );
 CREATE INDEX documents_id_idx ON documents (id);`)
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	var out strings.Builder
	cmd.DryRun = true
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var preview plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &preview))
	assert.Equal(t, router.DispositionRefuse, preview.Disposition)
	require.Len(t, preview.Statements, 2)
	for _, st := range preview.Statements {
		assert.Equal(t, router.DispositionRefuse, st.Disposition)
		assert.Equal(t, verdict.ReasonDestructiveChange, st.Reason)
		assert.Empty(t, st.Backend)
		assert.Empty(t, st.ExecSQL)
		assert.Empty(t, st.Execution)
	}
	assert.Equal(t, verdict.ReasonDestructiveChange, preview.Statements[0].Reason)
	assert.Equal(t, verdict.ReasonDestructiveChange, preview.Reason)
	assert.Empty(t, preview.Statements[0].Backend)
	assert.Empty(t, preview.Statements[0].ExecSQL)
	assert.Empty(t, preview.Statements[0].Execution)
	assert.Equal(t, plan.Fingerprint(preview.Statements), preview.Fingerprint)
	cmd.DryRun = false
	out.Reset()
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.ReasonDestructiveChange, result.Reason)
	assert.Empty(t, result.Verdicts)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Equal(t, before, after, "whole-plan admission must leave both columns and indexes unchanged")
}

// A desired file that retypes a column routes that statement to
// copy-and-swap. Without --copy-and-swap the whole plan is refused at
// admission, and the JSON result names the closed route by its cause so
// an importer can tell this refusal from any other capability boundary;
// the native ADD COLUMN ahead of the retype does not run either.
func TestMigrateDesiredTableRefusesACopyWhileTheRouteIsClosed(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
 id int PRIMARY KEY,
 owner_id bigint NOT NULL,
 body text
 );`)
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	var out strings.Builder
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.OutcomeRefused, result.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, result.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, result.Class)
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, result.Cause)
	assert.Empty(t, result.Verdicts, "whole-plan admission runs no statement")
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Equal(t, before, after, "neither the retype nor the add-column ran")
}

// A desired file that narrows a column of a partitioned table plans the
// retype through copy-and-swap, whose preflight takes the table as the
// root of a tree but copies it chunked by one integer key, so it refuses
// this tree's (id, created) key at admission, before any statement runs.
// The dry run must end in that same whole-plan refusal, plan included,
// instead of previewing a plan the run turns down. Both open the route,
// and the run gives it free disk, so the key is what refuses it.
func TestMigrateDesiredDryRunRefusesCopySwapOnACompositeKeyPartitionedParentLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id bigint NOT NULL,
			created date NOT NULL,
			note text,
			PRIMARY KEY (id, created)
		) PARTITION BY RANGE (created);
		CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`, schema))
	require.NoError(t, err)
	desired := `CREATE TABLE events (
 id bigint NOT NULL,
 created date NOT NULL,
 note varchar(10),
 PRIMARY KEY (id, created)
 ) PARTITION BY RANGE (created);`

	run := func(cmd *MigrateCmd) migrate.DesiredResult {
		var out strings.Builder
		require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused,
			"the refusal exit code must not depend on --dry-run")
		var result migrate.DesiredResult
		require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
		return result
	}
	dryRun := run(desiredCommand(t, url, schema, desired, "--dry-run", "--copy-and-swap"))
	applied := run(desiredCommand(t, url, schema, desired, "--copy-and-swap", "--free-disk", "1TiB"))

	assert.Equal(t, verdict.OutcomeRefused, dryRun.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.ClassCapabilityBoundary, dryRun.Class)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCausePKUnsupported), dryRun.Cause)
	assert.Empty(t, dryRun.Verdicts, "whole-plan admission runs no statement")
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
}

// A desired file that declares the partitioned table's row security as it
// stands, and narrows a column, plans only the retype, which the run hands
// to the same plan admission as a file without row security. The dry run
// ends in the run's whole-plan copy-and-swap refusal there too.
func TestMigrateDesiredRLSDryRunRefusesCopySwapOnACompositeKeyPartitionedParentLikeApply(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
			id bigint NOT NULL,
			created date NOT NULL,
			note text,
			PRIMARY KEY (id, created)
		) PARTITION BY RANGE (created);
		CREATE TABLE %[1]s.events_2026 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		ALTER TABLE %[1]s.events ENABLE ROW LEVEL SECURITY`, schema))
	require.NoError(t, err)
	desired := `CREATE TABLE events (
 id bigint NOT NULL,
 created date NOT NULL,
 note varchar(10),
 PRIMARY KEY (id, created)
 ) PARTITION BY RANGE (created);
 ALTER TABLE events ENABLE ROW LEVEL SECURITY;`

	run := func(cmd *MigrateCmd) migrate.DesiredResult {
		var out strings.Builder
		require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused,
			"the refusal exit code must not depend on --dry-run")
		var result migrate.DesiredResult
		require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
		return result
	}
	dryRun := run(desiredCommand(t, url, schema, desired, "--dry-run", "--copy-and-swap"))
	applied := run(desiredCommand(t, url, schema, desired, "--copy-and-swap", "--free-disk", "1TiB"))

	assert.Equal(t, verdict.OutcomeRefused, dryRun.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, dryRun.Reason)
	assert.Equal(t, verdict.Cause(preflight.CopySwapCausePKUnsupported), dryRun.Cause)
	assert.Equal(t, applied, dryRun, "the dry run must report the refusal the run reports")
}

func TestMigrateDesiredCreatesMissingTable(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	_, err := pool.Exec(t.Context(), "DROP TABLE "+schema+".documents")
	require.NoError(t, err)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
 id int PRIMARY KEY,
 owner_id int NOT NULL
 );`)
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, verdict.OutcomeExecuted, result.Outcome)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Len(t, after.Columns, 2)
	assert.Equal(t, "id", after.Columns[0].Name)
}

func TestMigrateDesiredDestructiveAndUnsupportedPreviewMatchesApply(t *testing.T) {
	url, schema, pool := desiredFixture(t)
	before, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	cmd := desiredCommand(t, url, schema, `CREATE TABLE documents (
  id int PRIMARY KEY,
  CONSTRAINT unique_id EXCLUDE USING btree (id WITH =)
 );`)
	var out strings.Builder
	cmd.DryRun = true
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var preview plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &preview))
	require.Len(t, preview.Statements, 2)
	assert.Equal(t, verdict.ReasonDestructiveChange, preview.Reason)
	assert.Equal(t, verdict.ClassByDesign, preview.Class)
	for _, st := range preview.Statements {
		assert.Equal(t, router.DispositionRefuse, st.Disposition)
		assert.Empty(t, st.ExecSQL)
	}
	out.Reset()
	cmd.DryRun = false
	require.ErrorIs(t, cmd.run(t.Context(), &out), verdict.ErrRefused)
	var result migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &result))
	assert.Equal(t, preview.Reason, result.Reason)
	assert.Equal(t, preview.Class, result.Class)
	assert.Empty(t, result.Verdicts)
	after, err := schemadiff.Introspect(t.Context(), pool, schema, "documents")
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
