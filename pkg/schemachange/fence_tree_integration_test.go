package schemachange_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// eventsWrites is one UPDATE per relation of the events tree, each naming
// that relation and a row its bound holds, keyed by the relation.
func (f shadowFixture) eventsWrites(names func(string) string) map[string]string {
	writes := map[string]string{}
	for name, id := range map[string]string{
		"events": "5", "events_low": "5", "events_high": "1500", "events_high_a": "1500", "events_high_b": "2500",
	} {
		writes[name] = `UPDATE ` + names(name) + ` SET note = note WHERE id = ` + id
	}
	return writes
}

// sourceName is the quoted, schema-qualified name of a source relation.
func (f shadowFixture) sourceName(name string) string {
	return f.schema + "." + name
}

// requireFenced requires sql to be refused by the write fence.
func (f shadowFixture) requireFenced(t *testing.T, sql string) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), sql)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "%s is refused by the server: %v", sql, err)
	assert.Equal(t, schemachange.WriteFenceSQLState, pgErr.Code, sql)
}

// fenceTree installs the write fence on the tree target proves, as a
// quiesced run does, after making the engine's schema the fence function
// lives in, which a run's checkpoint store makes first.
func (f shadowFixture) fenceTree(t *testing.T, target preflight.CopySwapTarget, lock *dbconn.TableLockSession) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{preflight.EngineSchema}.Sanitize())
	require.NoError(t, err)
	require.NoError(t, schemachange.InstallWriteFence(t.Context(), f.pool, lock, target))
}

// fencedRelations lists the relations in the fixture schema carrying the
// engine's fence trigger, by name.
func (f shadowFixture) fencedRelations(t *testing.T) []string {
	t.Helper()
	var fenced []string
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT COALESCE(array_agg(c.relname::text ORDER BY c.relname), '{}')
		  FROM pg_trigger tg
		  JOIN pg_class c ON c.oid = tg.tgrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND tg.tgname = $2`, f.schema, schemachange.WriteFenceTrigger).Scan(&fenced))
	return fenced
}

// A statement trigger fires only for a statement naming the relation it is
// on, so a fence on a tree's root alone would let a write naming one of its
// partitions through. The fence is on the root and every partition at
// every depth: a write naming any of them is refused, and so is a TRUNCATE
// of one leaf. Taking the fence off a tree an abandoned run leaves takes it
// off every one of them, and each takes writes again.
func TestWriteFenceCoversEveryPartitionOfATree(t *testing.T) {
	f := newShadowFixture(t)
	f.exec(t, eventsTree)
	target := f.proveTree(t, "events", 0)
	lock := f.lock(t, "events")

	f.fenceTree(t, target, lock)

	assert.Equal(t, []string{"events", "events_high", "events_high_a", "events_high_b", "events_low"}, f.fencedRelations(t))
	writes := f.eventsWrites(f.sourceName)
	for name, sql := range writes {
		t.Run("a write naming "+name+" is refused", func(t *testing.T) { f.requireFenced(t, sql) })
	}
	f.requireFenced(t, `TRUNCATE `+f.schema+`.events_high_b`)

	require.NoError(t, schemachange.DropWriteFence(t.Context(), f.pool, lock, target, schemachange.Options{}))

	assert.Empty(t, f.fencedRelations(t))
	for name, sql := range writes {
		_, err := f.pool.Exec(t.Context(), sql)
		assert.NoError(t, err, "a write naming %s is taken once the fence is off", name)
	}
}

// A quiesced tree's proof holds only while every partition stays fenced: a
// fence disabled on one leaf lets writes naming that leaf through, which
// the verification pass never saw, so the swap refuses under its lock,
// naming the leaf. Once the fence is enabled again the same swap goes
// through.
func TestCutoverTreeRefusesWhenAPartitionsFenceWasDisabled(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.fenceTree(t, s.target, s.lock)
	f.exec(t, `ALTER TABLE %s.events_high_a DISABLE TRIGGER `+schemachange.WriteFenceTrigger)

	_, err := f.cutoverTree(t, s, schemachange.WithWriteFence(schemachange.CutoverOptions{}))
	assert.Equal(t, schemachange.CauseCutoverUnfenced, schemachange.RefusalCauseOf(err))
	assert.ErrorContains(t, err, `the write fence on `+f.schema+`.events_high_a has tgenabled "D"`)

	f.exec(t, `ALTER TABLE %s.events_high_a ENABLE ALWAYS TRIGGER `+schemachange.WriteFenceTrigger)
	_, err = f.cutoverTree(t, s, schemachange.WithWriteFence(schemachange.CutoverOptions{}))
	assert.NoError(t, err)
}

// The fence rides each relation's rename to its _old name in the swap. A
// run that keeps its retained tree for a rollback window takes the fence
// off the old root and every old partition, so each takes writes the
// moment it is renamed back.
func TestDropWriteFenceFromOldUnfencesTheWholeRetainedTree(t *testing.T) {
	f := newShadowFixture(t)
	s := f.stageEventsTree(t)
	f.fenceTree(t, s.target, s.lock)
	swapped, err := f.cutoverTree(t, s, schemachange.WithWriteFence(schemachange.CutoverOptions{}))
	require.NoError(t, err)
	require.Len(t, f.fencedRelations(t), 5, "the fence rode the renames onto the old tree")

	require.NoError(t, schemachange.DropWriteFenceFromOld(t.Context(), f.pool, s.lock, swapped))

	assert.Empty(t, f.fencedRelations(t))
	for name, sql := range f.eventsWrites(f.oldName) {
		_, err := f.pool.Exec(t.Context(), sql)
		assert.NoError(t, err, "a write naming %s's retained source is taken", name)
	}
}
