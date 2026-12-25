package executor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests are a partition's own index, attached to no partitioned
// index, that reads the retyped column. ALTER COLUMN TYPE relabels a plain
// valid one with its partition and rebuilds every other one under the
// tree's ACCESS EXCLUSIVE lock, so the retype refuses those before it
// builds a copy, and the swap refuses one that appears while it builds.

// requireRefusedOverPartitionIndex creates eventsRetypeTree and the
// partition index sql declares, with %[1]s for the schema, then widens
// events.code, and asserts the retype refused it before it built a copy,
// with ErrRetypeIndexShape naming index, and left the column as it was.
func requireRefusedOverPartitionIndex(t *testing.T, sql, index string) {
	t.Helper()
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, sql)

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Contains(t, err.Error(), qualifiedName(f.schema, index))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
	})
}

// An expression index on one partition reads code through lower(), which
// the statement rebuilds even where it relabels the column.
func TestRetypePartitionedColumnRefusesAPartitionsOwnExpressionIndex(t *testing.T) {
	requireRefusedOverPartitionIndex(t, `
		CREATE INDEX events_2026_lower_code_idx ON %[1]s.events_2026 (lower(code))`,
		"events_2026_lower_code_idx")
}

// A partial index on one partition whose predicate reads code is rebuilt
// the same way.
func TestRetypePartitionedColumnRefusesAPartitionsOwnPartialIndex(t *testing.T) {
	requireRefusedOverPartitionIndex(t, `
		CREATE INDEX events_2026_day_idx ON %[1]s.events_2026 (day)
			WHERE code <> 'test'`,
		"events_2026_day_idx")
}

// A unique index on one partition that a concurrent build left invalid,
// over duplicate codes, is rebuilt by the statement, which would fail on
// the duplicates under the tree's lock.
func TestRetypePartitionedColumnRefusesAPartitionsOwnInvalidIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `
			INSERT INTO %[1]s.events VALUES
				(4, 'a', 'us', '2026-05-01')`)
		_, err := f.pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE UNIQUE INDEX CONCURRENTLY events_2026_code_key ON %[1]s.events_2026 (code)`, f.schema))
		require.Error(t, err, "the duplicate codes leave the build's index invalid")

		_, err = f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Contains(t, err.Error(), qualifiedName(f.schema, "events_2026_code_key")+" on partition events_2026 is invalid")
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Zero(t, f.retypeCopyCount(t), "no copy was built")
	})
}

// A plain valid index on one partition is relabeled with its partition, so
// the retype runs and the index keeps its storage.
func TestRetypePartitionedColumnKeepsAPartitionsOwnPlainIndex(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		f.exec(t, eventsRetypeTree)
		f.exec(t, `CREATE INDEX events_2026_code_idx ON %[1]s.events_2026 (code)`)
		before := f.retypeIndexes(t, "events_2026")["events_2026_code_idx"]

		_, err := f.retype(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`)

		require.NoError(t, err)
		assert.Equal(t, "character varying(20)", f.columnTypeOf(t, "events", "code"))
		after := f.retypeIndexes(t, "events_2026")["events_2026_code_idx"]
		assert.Equal(t, before.filenode, after.filenode, "the index was relabeled, not rebuilt")
	})
}

// An expression index on a partition created after the copies were built
// is refused by the swap under the tree's lock, before it drops anything,
// and the copies stay for a rerun.
func TestRetypeSwapRefusesAPartitionIndexAddedAfterTheCopies(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		root, copies := f.codeKeyCopies(t)
		f.exec(t, `CREATE INDEX events_2027_eu_lower_code_idx ON %[1]s.events_2027_eu (lower(code))`)

		err := f.swapCodeKeyCopies(t, `ALTER TABLE %[1]s.events ALTER COLUMN code TYPE varchar(20)`, root, copies)

		require.ErrorIs(t, err, ErrRetypeIndexShape)
		assert.Contains(t, err.Error(), qualifiedName(f.schema, "events_2027_eu_lower_code_idx"))
		assert.Equal(t, "character varying(10)", f.columnTypeOf(t, "events", "code"))
		assert.Equal(t, root.oid, f.retypeIndexes(t, "events")["events_code_day_key"].oid, "the partitioned index was not dropped")
		assert.Equal(t, 3, f.retypeCopyCount(t), "the copies stay")
	})
}
