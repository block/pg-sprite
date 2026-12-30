package executor

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// These tests take over the DEFAULT partition's proof that v0.5.13 left
// under a plain key expression. v0.5.13 wrote the key `((a + b))` as the
// deparser renders it, `(a + b)`, so its exclusion of the bound, and the
// name derived from it, differ from this release's. The expression and the
// name below are what v0.5.13 derives for this parent and bound.

const (
	eventsDeparsedParent = `
		CREATE TABLE %[1]s.events (
			id bigint,
			a integer,
			b integer
		) PARTITION BY RANGE ((a + b));
		CREATE TABLE %[1]s.events_default PARTITION OF %[1]s.events DEFAULT;
		CREATE TABLE %[1]s.events_low (
			id bigint,
			a integer,
			b integer
		)`
	attachEventsLowOnline = `ALTER TABLE %[1]s.events
		ATTACH PARTITION events_low
		FOR VALUES FROM (0) TO (100)`
	deparsedDefaultProofName = "pgsprite_attach_default_a3c6759d47f8067e"
	deparsedDefaultProofExpr = `NOT ((a + b) IS NOT NULL AND (a + b) OPERATOR("pg_catalog".>=) CAST('0' AS integer) AND (a + b) OPERATOR("pg_catalog".<) CAST('100' AS integer))`
)

// addDeparsedDefaultProof adds the DEFAULT partition's proof as a v0.5.13
// run that stopped before its validation left it: NOT VALID.
func (f attachProofFixture) addDeparsedDefaultProof(t *testing.T) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), "ALTER TABLE "+pgx.Identifier{f.schema, "events_default"}.Sanitize()+
		" ADD CONSTRAINT "+pgx.Identifier{deparsedDefaultProofName}.Sanitize()+" CHECK ("+deparsedDefaultProofExpr+") NOT VALID")
	require.NoError(t, err)
}

// A rerun of the attach takes the stopped v0.5.13 run's DEFAULT proof for
// its own: it validates that CHECK, attaches without scanning either table,
// and withdraws it, so the DEFAULT partition is left with no proof that
// would refuse the rows the parent routes there for the bound.
func TestAttachPartitionOnlineTakesTheDefaultProofADeparsedKeyLeft(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsDeparsedParent)
		f.exec(t, `
			INSERT INTO %[1]s.events VALUES (1, 100, 50);
			INSERT INTO %[1]s.events_low VALUES (2, 1, 2)`)
		f.addDeparsedDefaultProof(t)

		f.requireAttachesWithoutAScan(t, "events", "events_low", "events_default", attachEventsLowOnline,
			"FOR VALUES FROM (0) TO (100)")
	})
}

// The leftovers list names the stopped v0.5.13 run's DEFAULT proof under
// its own name, and the drop takes it off.
func TestDropAttachLeftoversTakesOffTheDefaultProofADeparsedKeyLeft(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsDeparsedParent)
		f.addDeparsedDefaultProof(t)
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
		require.NoError(t, err)
		sql := fmt.Sprintf(attachEventsLowOnline, f.schema)

		left, err := AttachLeftovers(t.Context(), f.pool, pt, sql)
		require.NoError(t, err)
		want := []AttachLeftover{{Kind: AttachLeftoverDefaultProof, Schema: f.schema, Table: "events_default", Constraint: deparsedDefaultProofName, Validated: false}}
		assert.Equal(t, want, left)

		dropped, err := DropAttachLeftovers(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt, sql, left, attachFlowOptions.HolderWait)
		require.NoError(t, err)
		assert.Equal(t, want, dropped)
		assert.Empty(t, f.proofConstraints(t, "events_default"))
	})
}
