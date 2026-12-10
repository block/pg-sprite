package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// These tests cover the refusals planning a desired partitions file makes
// before anything runs, and the scratch copy's handling of live partitions
// spread across schemas. The fixtures are in
// desired_partitions_integration_test.go.

// A live DEFAULT partition refuses a plan that would create any partition
// beside it: the online attach would open a write window on the DEFAULT
// partition, which a desired-state plan does not accept, so diff refuses
// it instead of printing a plan the run then refuses.
func TestPlanPartitionsRefusesACreateBesideADefaultPartition(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, _, schema := newSchema(t, `
		CREATE TABLE %[1]s.events_p_rest PARTITION OF %[1]s.events DEFAULT`)
	desired := parsePartitions(t, `
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');`)

	_, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CausePartitionParentDefault, refused.Cause)
	assert.Contains(t, refused.Error(), "events_p_rest")
	assert.NotContains(t, livePartitions(t, pool, schema), "events_p2026_01")
}

// A parent that is an ordinary table cannot take a partition, so the file
// is refused before anything runs.
func TestPlanPartitionsRefusesAParentThatIsNotPartitioned(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, _, schema := newSchema(t, `
		CREATE TABLE %[1]s.audit (
		    id bigint PRIMARY KEY
		)`)
	desired := parsePartitions(t, `
CREATE TABLE audit_p1 PARTITION OF audit
    FOR VALUES FROM (1) TO (100);`)

	_, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CausePartitionParentNotPartitioned, refused.Cause)
}

// A declared bound the server rejects on its own, here an empty range whose
// lower bound is above its upper, is the file's fault: the error names the
// statement and carries the server's SQLSTATE.
func TestPlanPartitionsReportsABoundTheServerRejects(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, _, schema := newSchema(t, "")
	desired := parsePartitions(t, `
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-02-01') TO ('2026-01-01');`)

	_, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	rejected, ok := errors.AsType[*schemadiff.DesiredStatementError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "42P17", rejected.Err.Code)
	assert.Contains(t, rejected.Statement, "events_p2026_01")
}

// Two declared partitions that overlap each other, with nothing live, are
// refused as an overlap: each bound is valid alone, and the second
// overlaps the first, which the plan creates first.
func TestPlanPartitionsRefusesTwoDeclaredPartitionsThatOverlap(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, _, schema := newSchema(t, "")
	desired := parsePartitions(t, `
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
CREATE TABLE events_p2026_01_late PARTITION OF events
    FOR VALUES FROM ('2026-01-15') TO ('2026-02-15');`)

	_, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CausePartitionBoundOverlap, refused.Cause)
	assert.Contains(t, refused.Error(), "events_p2026_01_late")
}

// The scratch copy is one flat schema, so live partitions of the same name
// in two schemas, or a live partition in another schema named like a
// declared one, must not collide there. Here events has events_p_past in
// its own schema and in a second one, and a live partition in the second
// schema shares the declared events_p2026_02's name: the plan still
// creates the declared partitions that overlap nothing.
func TestPlanPartitionsCopiesSameNamedLivePartitionsFromTwoSchemas(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, _, schema := newSchema(t, `
		CREATE TABLE %[1]s.events_p_past PARTITION OF %[1]s.events FOR VALUES FROM (MINVALUE) TO ('2025-01-01')`)
	other := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[2]s.events_p_past PARTITION OF %[1]s.events FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
		CREATE TABLE %[2]s.events_p2026_02 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-03-01') TO ('2026-04-01')`, schema, other))
	require.NoError(t, err)
	desired := parsePartitions(t, `
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
CREATE TABLE events_p2026_02 PARTITION OF events
    FOR VALUES FROM ('2026-02-01') TO ('2026-03-01');`)

	report, err := diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	require.NoError(t, err)
	require.Len(t, report.Statements, 2)
	assert.Equal(t, fmt.Sprintf("CREATE TABLE %[1]s.events_p2026_02 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-02-01') TO ('2026-03-01')", schema),
		report.Statements[1].SQL)
}

// An overlap with a live partition copied onto the scratch copy under a
// stand-in name says which live partition the stand-in is, since the
// server's message names the stand-in.
func TestPlanPartitionsNamesTheLivePartitionBehindAStandIn(t *testing.T) {
	newSchema := partitionsServer(t)
	pool, _, schema := newSchema(t, "")
	other := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[2]s.events_p2026_01 PARTITION OF %[1]s.events FOR VALUES FROM ('2026-01-01') TO ('2026-02-01')`, schema, other))
	require.NoError(t, err)
	desired := parsePartitions(t, `
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');`)

	_, err = diffplan.PlanPartitions(t.Context(), pool, schema, desired)
	refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, schemadiff.CausePartitionBoundOverlap, refused.Cause)
	assert.Contains(t, refused.Error(), fmt.Sprintf("events_p2026_01_1 is %s.events_p2026_01", other))
}
