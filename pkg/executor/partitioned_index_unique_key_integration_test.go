package executor_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
)

// eventsByRegionThenKind creates events, partitioned by region, with a leaf
// partition for 'us' and a partition for 'eu' that is itself partitioned by
// subKey, with one leaf, kindBound, and returns the partition names.
func (f partitionedFixture) eventsByRegionThenKind(t *testing.T, kindType, subKey, kindBound string) []string {
	t.Helper()
	f.exec(t, `CREATE TABLE %s.events (
	id bigint NOT NULL,
	region text NOT NULL,
	kind `+kindType+` NOT NULL
) PARTITION BY LIST (region)`, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.events_us PARTITION OF %[1]s.events
	FOR VALUES IN ('us')`, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.events_eu PARTITION OF %[1]s.events
	FOR VALUES IN ('eu')
	PARTITION BY `+subKey, f.schema)
	f.exec(t, `CREATE TABLE %[1]s.events_eu_a PARTITION OF %[1]s.events_eu
	FOR VALUES `+kindBound, f.schema)
	return []string{"events_us", "events_eu", "events_eu_a"}
}

// requireMismatchRefused asserts that the dry run's admission and the build
// both refuse sql with the same typed refusal, naming events_eu's kind
// column with want, and that nothing was created on any table of the tree.
func (f partitionedFixture) requireMismatchRefused(t *testing.T, sql string, partitions []string, want executor.MismatchedPartitionKeyColumn) {
	t.Helper()
	expected := &executor.UniqueIndexPartitionKeyError{Schema: f.schema, Index: "idx_events_key", Missing: []executor.MissingPartitionKey{
		{Schema: f.schema, Table: "events_eu", Mismatched: []executor.MismatchedPartitionKeyColumn{want}},
	}}

	dryErr := executor.AdmitPartitionedUniqueIndex(t.Context(), f.pool, sql)
	keyErr, ok := errors.AsType[*executor.UniqueIndexPartitionKeyError](dryErr)
	require.True(t, ok, "dry run: got %v", dryErr)
	assert.Equal(t, expected, keyErr, "dry run")

	_, err := f.buildErr(t, "events", sql)
	keyErr, ok = errors.AsType[*executor.UniqueIndexPartitionKeyError](err)
	require.True(t, ok, "build: got %v", err)
	assert.Equal(t, expected, keyErr, "build")
	assert.Equal(t, executor.CodeUniqueIndexPartitionKey, executor.OutcomeCode(err))
	f.requireNothingBuilt(t, "events", partitions...)
}

// requireUniqueBuilt asserts that the dry run admits sql and the build
// creates the index over the whole tree.
func (f partitionedFixture) requireUniqueBuilt(t *testing.T, sql string) {
	t.Helper()
	require.NoError(t, executor.AdmitPartitionedUniqueIndex(t.Context(), f.pool, sql))
	f.build(t, "events", sql)
	f.requireCovered(t, "events", "idx_events_key", "events_us", "events_eu")
	f.requireCovered(t, "events_eu", f.derived(t, "idx_events_key", "events_eu"), "events_eu_a")
}

// PostgreSQL requires a unique index on a partitioned table to name each
// partition key column under the key's collation and with the equality
// operator of the key's operator class. It checks a sub-partitioned
// partition only at that partition's own step, after the parent's index
// exists, so without the build's own check a mismatch below the parent would
// leave the parent's invalid index for every rerun to fail on again. The
// build and the dry run refuse it first, with nothing created.
func TestPartitionedUniqueIndexMatchesEachSubPartitionKeysCollationAndEquality(t *testing.T) {
	withPartitionedServer(t, func(t *testing.T, newFixture func(t *testing.T) partitionedFixture) {
		// events_eu's key takes the column's default collation; the index
		// names kind under "C", another collation, whatever the database's
		// default is.
		t.Run("a key column under another collation than the sub-partition key's", func(t *testing.T) {
			f := newFixture(t)
			partitions := f.eventsByRegionThenKind(t, "text", "LIST (kind)", "IN ('click')")

			f.requireMismatchRefused(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind COLLATE "C")`, f.schema),
				partitions, executor.MismatchedPartitionKeyColumn{Column: "kind", Mismatch: executor.PartitionKeyMismatchCollation, Want: "pg_catalog.default"})

			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind)`, f.schema))
		})

		// The key names its own collation, so an index element that takes
		// the column's default does not match it, and one that names the
		// key's collation does.
		t.Run("a sub-partition key under its own collation", func(t *testing.T) {
			f := newFixture(t)
			partitions := f.eventsByRegionThenKind(t, "text", `LIST (kind COLLATE "C")`, "IN ('click')")

			f.requireMismatchRefused(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind)`, f.schema),
				partitions, executor.MismatchedPartitionKeyColumn{Column: "kind", Mismatch: executor.PartitionKeyMismatchCollation, Want: "pg_catalog.C"})

			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind COLLATE "C")`, f.schema))
		})

		// record_image_ops compares composite values by their binary image
		// (*=), not with record_ops's = that the sub-partition key uses.
		t.Run("an operator class with another equality operator than the sub-partition key's", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `CREATE TYPE %s.pair AS (a int, b int)`, f.schema)
			partitions := f.eventsByRegionThenKind(t, f.schema+".pair", "LIST (kind)", "IN ('(1,2)')")

			f.requireMismatchRefused(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind record_image_ops)`, f.schema),
				partitions, executor.MismatchedPartitionKeyColumn{Column: "kind", Mismatch: executor.PartitionKeyMismatchEquality, Want: "pg_catalog.record_ops"})

			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind)`, f.schema))
		})

		// varchar has no default btree class of its own. It reaches both
		// bpchar_ops and text_ops through binary-coercible casts, and the
		// server takes text_ops, text being the preferred string type, so an
		// element that names no class compares with =(text,text). The
		// sub-partition key's bpchar_pattern_ops compares with
		// =(character,character), another operator.
		t.Run("a varchar key column under its default class against a bpchar class key", func(t *testing.T) {
			f := newFixture(t)
			partitions := f.eventsByRegionThenKind(t, "varchar", "LIST (kind bpchar_pattern_ops)", "IN ('click')")

			f.requireMismatchRefused(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind)`, f.schema),
				partitions, executor.MismatchedPartitionKeyColumn{Column: "kind", Mismatch: executor.PartitionKeyMismatchEquality, Want: "pg_catalog.bpchar_pattern_ops"})

			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind bpchar_pattern_ops)`, f.schema))
		})

		// varchar_pattern_ops compares with the same =(text,text) as the
		// text_ops a varchar element takes by default, so an element that
		// names no class matches the key and the index is built.
		t.Run("a varchar key column under its default class against a varchar pattern key", func(t *testing.T) {
			f := newFixture(t)
			f.eventsByRegionThenKind(t, "varchar", "LIST (kind varchar_pattern_ops)", "IN ('click')")

			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind)`, f.schema))
		})

		// A collation the index names without a schema resolves in the
		// request's schema, after the catalog, and a schema-qualified one in
		// its schema; "C" is another collation object than kind_c, whatever
		// their locales.
		t.Run("a collation in the request's schema, unqualified and qualified", func(t *testing.T) {
			f := newFixture(t)
			f.exec(t, `CREATE COLLATION %s.kind_c (provider = libc, locale = 'C')`, f.schema)
			partitions := f.eventsByRegionThenKind(t, "text",
				fmt.Sprintf(`LIST (kind COLLATE %s.kind_c)`, f.schema), "IN ('click')")

			f.requireMismatchRefused(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind COLLATE "C")`, f.schema),
				partitions, executor.MismatchedPartitionKeyColumn{Column: "kind", Mismatch: executor.PartitionKeyMismatchCollation, Want: f.schema + ".kind_c"})

			require.NoError(t, executor.AdmitPartitionedUniqueIndex(t.Context(), f.pool,
				fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %[1]s.events (region, id, kind COLLATE %[1]s.kind_c)`, f.schema)),
				"the schema-qualified name resolves to the key's collation")
			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind COLLATE kind_c)`, f.schema))
		})

		// A hash partition key's equality is its hash operator class's,
		// which for text is the same = the index's btree class compares
		// with, so the index matches it.
		t.Run("a hash sub-partition key matches the index's btree equality", func(t *testing.T) {
			f := newFixture(t)
			f.eventsByRegionThenKind(t, "text", "HASH (kind)", "WITH (MODULUS 1, REMAINDER 0)")

			f.requireUniqueBuilt(t, fmt.Sprintf(`CREATE UNIQUE INDEX idx_events_key ON %s.events (region, id, kind)`, f.schema))
		})
	})
}
