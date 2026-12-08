package executor

import (
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// These tests cover the online CREATE TABLE ... PARTITION OF's branches the
// end-to-end tests leave: a tracked run, a partition in another schema than
// its parent, an unqualified parent, and a relation other than a table
// already under the partition's name.

// createOnlineAsStep runs the online create of the statement, with %[1]s
// standing for the fixture's schema, preflighting the events table, as the
// run step at.
func (f attachProofFixture) createOnlineAsStep(t *testing.T, sql string, at RunStep) (AttachPartitionReport, error) {
	t.Helper()
	pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
	require.NoError(t, err)
	return CreatePartitionOnlineAsStep(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, fmt.Sprintf(sql, f.schema), attachFlowOptions, at)
}

// relationKind returns the OID and relkind of the relation named name in
// the fixture's schema.
func (f attachProofFixture) relationKind(t *testing.T, name string) (uint32, string) {
	t.Helper()
	var oid uint32
	var relkind string
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT oid, relkind::text FROM pg_class WHERE oid = $1::regclass`,
		pgx.Identifier{f.schema, name}.Sanitize()).Scan(&oid, &relkind))
	return oid, relkind
}

// relationName returns the schema and name of the relation with the OID,
// read from the catalog rather than through regclass, whose text form
// leaves out a schema on the search_path.
func (f attachProofFixture) relationName(t *testing.T, oid uint32) (string, string) {
	t.Helper()
	var schema, name string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT n.nspname, c.relname
		  FROM pg_class c
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.oid = $1`, oid).Scan(&schema, &name))
	return schema, name
}

// sameReportAcrossSchemas is rep with what names its fixture's schema, and
// its wall-clock duration, cleared, so two runs of one statement on two
// fixtures compare equal when they did the same steps.
func sameReportAcrossSchemas(rep AttachPartitionReport) AttachPartitionReport {
	rep.ParentSchema, rep.Schema, rep.Duration = "", "", 0
	return rep
}

// A tracked run reports the table's create as a brief statement of its
// step: the CREATE TABLE ... (LIKE parent ...) the run executes in place of
// the CREATE TABLE ... PARTITION OF. The schema no_such_schema does not
// exist, so the create is the last statement the run starts, and fails
// with the server's invalid_schema_name, leaving no table and no step in the
// report. The parent's own refusals all pass first: the name is free, and
// the bound and the DEFAULT partition are provable. The same statement run
// without a tracker returns the same report and the same failure.
func TestCreatePartitionOnlineAsStepReportsTheTableCreateOnTheRunStep(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		const createInMissingSchema = `CREATE TABLE no_such_schema.events_2027
			PARTITION OF %[1]s.events
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`
		tracker, err := progress.NewTracker(&skewedClock{now: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)})
		require.NoError(t, err)
		tracker.Start(1, progress.OperationBrief)

		rep, err := f.createOnlineAsStep(t, createInMissingSchema, RunStep{Tracker: tracker, Step: 1})
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "want the server's error, got %v", err)
		assert.Equal(t, sqlstateInvalidSchemaName, pgErr.Code)
		assert.Equal(t, AttachPartitionReport{ParentSchema: f.schema, Parent: "events"}, rep)

		snap, err := tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, snap.Step)
		assert.Equal(t, progress.OperationBrief, snap.Detail.Operation)
		assert.Equal(t, fmt.Sprintf(`CREATE TABLE "no_such_schema"."events_2027" (LIKE %s.%s`+
			` INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING STORAGE INCLUDING COMPRESSION INCLUDING CONSTRAINTS)`,
			pgx.Identifier{f.schema}.Sanitize(), pgx.Identifier{"events"}.Sanitize()), snap.Detail.Statement)
		assert.False(t, f.tableExists(t, "events_2027"))

		untracked, err := f.createOnline(t, createInMissingSchema)
		pgErr, ok = errors.AsType[*pgconn.PgError](err)
		require.True(t, ok, "want the server's error, got %v", err)
		assert.Equal(t, sqlstateInvalidSchemaName, pgErr.Code)
		assert.Equal(t, sameReportAcrossSchemas(rep), sameReportAcrossSchemas(untracked))
	})
}

// A tracked run that creates and attaches the partition reports the same
// steps as the run without a tracker on a second, identical parent: the
// tracker observes the run and changes nothing it does. Its last statement,
// the drop of the DEFAULT partition's proof CHECK, is still on the run's step.
func TestCreatePartitionOnlineAsStepReportsWhatTheUntrackedRunReports(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		tracked := newFixture(t)
		tracked.exec(t, eventsCreateParent)
		untracked := newFixture(t)
		untracked.exec(t, eventsCreateParent)
		tracker, err := progress.NewTracker(&skewedClock{now: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)})
		require.NoError(t, err)
		tracker.Start(1, progress.OperationBrief)

		rep, err := tracked.createOnlineAsStep(t, createEvents2027Online, RunStep{Tracker: tracker, Step: 1})
		require.NoError(t, err)
		require.NotEmpty(t, rep.Steps)
		assert.Equal(t, AttachPartitionStep{Kind: AttachPartitionStepTable, Name: "events_2027", Action: "created"}, rep.Steps[0])
		assert.True(t, rep.Attached)
		assert.Equal(t, tracked.schema, rep.Schema)
		assert.Zero(t, rep.Duration, "the run is timed on the tracker's standing clock")

		want, err := untracked.createOnline(t, createEvents2027Online)
		require.NoError(t, err)
		assert.Equal(t, untracked.schema, want.Schema)
		assert.Equal(t, sameReportAcrossSchemas(want), sameReportAcrossSchemas(rep))

		snap, err := tracker.Progress(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, snap.Step)
		assert.Equal(t, progress.OperationBrief, snap.Detail.Operation)
		// The run's last statement drops the DEFAULT partition's proof CHECK
		// after the attach; its name ends in a hash of its expression.
		assert.Regexp(t, `^`+regexp.QuoteMeta(fmt.Sprintf(`ALTER TABLE %s.%s DROP CONSTRAINT "pgsprite_attach_default_`,
			pgx.Identifier{tracked.schema}.Sanitize(), pgx.Identifier{"events_default"}.Sanitize()))+`[0-9a-f]{16}"$`,
			snap.Detail.Statement)
	})
}

// A name qualified into another schema than the parent's creates the table
// there, as the plain statement would, and attaches it to the parent: the
// create and the attach both take the schema the statement spells. Nothing
// under the name is created in the parent's schema.
func TestCreatePartitionOnlineCreatesAPartitionInAnotherSchemaThanTheParents(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		other := newFixture(t).schema
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
		require.NoError(t, err)

		rep, err := CreatePartitionOnline(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, fmt.Sprintf(`CREATE TABLE %[2]s.events_2027
			PARTITION OF %[1]s.events
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, f.schema, other), attachFlowOptions)
		require.NoError(t, err)
		require.NotEmpty(t, rep.Steps)
		assert.Equal(t, AttachPartitionStep{Kind: AttachPartitionStepTable, Name: "events_2027", Action: "created"}, rep.Steps[0])
		assert.True(t, rep.Attached)
		assert.Equal(t, other, rep.Schema)
		assert.Equal(t, "events_2027", rep.Table)
		assert.Equal(t, f.schema, rep.ParentSchema)
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", rep.Bound)
		assert.False(t, f.tableExists(t, "events_2027"))

		var parent uint32
		var bound string
		require.NoError(t, f.pool.QueryRow(t.Context(), `
			SELECT h.inhparent, pg_get_expr(c.relpartbound, c.oid)
			  FROM pg_class c
			  JOIN pg_inherits h ON h.inhrelid = c.oid
			 WHERE c.oid = $1::regclass`,
			pgx.Identifier{other, "events_2027"}.Sanitize()).Scan(&parent, &bound))
		parentSchema, parentName := f.relationName(t, parent)
		assert.Equal(t, [2]string{f.schema, "events"}, [2]string{parentSchema, parentName})
		assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", bound)

		var landed uint32
		require.NoError(t, f.pool.QueryRow(t.Context(), fmt.Sprintf(`INSERT INTO %s.events (day, total, account_id)
			VALUES ('2027-05-01', 2, 10) RETURNING tableoid`, pgx.Identifier{f.schema}.Sanitize())).Scan(&landed))
		landedSchema, landedName := f.relationName(t, landed)
		assert.Equal(t, [2]string{other, "events_2027"}, [2]string{landedSchema, landedName})
	})
}

// An unqualified parent is refused before anything runs: the online create
// runs as the online attach of the same parent, whose shape admission takes
// only a schema-qualified partitioned table, so the refusal is the attach's
// shape refusal, not the CREATE's. The plain statement would resolve the
// parent through the search_path; the online one does not guess which
// table that is. No table is created.
func TestCreatePartitionOnlineRefusesAnUnqualifiedParent(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)

		rep, err := f.createOnline(t, `CREATE TABLE %[1]s.events_2027
			PARTITION OF events
			FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`)
		require.ErrorIs(t, err, ErrAttachPartitionUnsupportedShape)
		assert.NotErrorIs(t, err, statement.ErrCreatePartitionShape)
		assert.Equal(t, CodeAttachPartitionUnsupportedShape, OutcomeCode(err))
		assert.Equal(t, AttachPartitionReport{ParentSchema: f.schema, Parent: "events"}, rep)
		assert.False(t, f.tableExists(t, "events_2027"))
	})
}

// An index under the partition's name is not a table the create can make or
// resume. The create step finds the name taken and leaves the relation to
// the attach, which refuses what is not a plain table; the report records
// the table step as found, and names no attached table because the attach
// refused before it resolved one. The index is left as it was, still on
// accounts, and no table is created.
func TestCreatePartitionOnlineLeavesAnIndexUnderTheNameToTheAttachsRefusal(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `CREATE INDEX events_2027 ON %[1]s.accounts (id)`)
		before, relkind := f.relationKind(t, "events_2027")
		require.Equal(t, "i", relkind)

		rep, err := f.createOnline(t, createEvents2027Online)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Equal(t, []AttachPartitionStep{{Kind: AttachPartitionStepTable, Name: "events_2027", Action: "found"}}, rep.Steps)
		assert.Empty(t, rep.Schema)
		assert.Empty(t, rep.Table)
		assert.False(t, rep.Attached)

		after, relkind := f.relationKind(t, "events_2027")
		assert.Equal(t, before, after)
		assert.Equal(t, "i", relkind)
		var indexed uint32
		require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT indrelid FROM pg_index WHERE indexrelid = $1`, after).Scan(&indexed))
		indexedSchema, indexedName := f.relationName(t, indexed)
		assert.Equal(t, [2]string{f.schema, "accounts"}, [2]string{indexedSchema, indexedName})
		assert.Empty(t, f.proofConstraints(t, "events_default"))
	})
}

// A view under the partition's name is refused the same way: the create
// step finds the name taken and records the table step as found, and the
// attach refuses a relation that is not a plain table. The view keeps its
// definition, and no table is created.
func TestCreatePartitionOnlineLeavesAViewUnderTheNameToTheAttachsRefusal(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsCreateParent)
		f.exec(t, `CREATE VIEW %[1]s.events_2027 AS
			SELECT id, day
			  FROM %[1]s.events
			 WHERE day >= '2027-01-01'`)
		before, relkind := f.relationKind(t, "events_2027")
		require.Equal(t, "v", relkind)
		viewDefinition := func() string {
			var def string
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT pg_get_viewdef($1::oid)`, before).Scan(&def))
			return def
		}
		definition := viewDefinition()

		rep, err := f.createOnline(t, createEvents2027Online)
		require.ErrorIs(t, err, ErrAttachPartitionTable)
		assert.Equal(t, CodeAttachPartitionTable, OutcomeCode(err))
		assert.Equal(t, []AttachPartitionStep{{Kind: AttachPartitionStepTable, Name: "events_2027", Action: "found"}}, rep.Steps)
		assert.Empty(t, rep.Schema)
		assert.Empty(t, rep.Table)
		assert.False(t, rep.Attached)

		after, relkind := f.relationKind(t, "events_2027")
		assert.Equal(t, before, after)
		assert.Equal(t, "v", relkind)
		assert.Equal(t, definition, viewDefinition())
		assert.Empty(t, f.proofConstraints(t, "events_default"))
	})
}
