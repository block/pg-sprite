package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// Partitions FROM (1) TO (10) and FROM (20) TO (MAXVALUE) on a single
// integer key: the DEFAULT partition's proof is NOT of the key's IS NOT NULL
// and the OR of the two bounds, each without its own IS NOT NULL, as the
// server writes its DEFAULT partition's constraint.
func TestDefaultBoundCheckRange(t *testing.T) {
	key := attachKey{strategy: statement.PartitionByRange, columns: []attachKeyColumn{btreeColumn(`"n"`, "integer")}}
	check, err := defaultBoundCheck(key, []attachBound{
		{strategy: statement.PartitionByRange, lower: []boundValue{value("1")}, upper: []boundValue{value("10")}},
		{strategy: statement.PartitionByRange, lower: []boundValue{value("20")}, upper: []boundValue{maxValue}},
	})
	require.NoError(t, err)
	assert.Equal(t, `NOT ("n" IS NOT NULL AND (`+
		`("n" OPERATOR("pg_catalog".>=) 1 AND "n" OPERATOR("pg_catalog".<) 10)`+
		` OR "n" OPERATOR("pg_catalog".>=) 20))`, check)

	check, err = defaultBoundCheck(key, []attachBound{
		{strategy: statement.PartitionByRange, lower: []boundValue{value("1")}, upper: []boundValue{value("10")}},
	})
	require.NoError(t, err)
	assert.Equal(t, `NOT ("n" IS NOT NULL AND ("n" OPERATOR("pg_catalog".>=) 1 AND "n" OPERATOR("pg_catalog".<) 10))`, check)
}

// List partitions IN ('eu') and IN (NULL, 'us'): the DEFAULT partition's
// proof is NOT of one list of every value, with IS NULL since a partition
// takes NULL; without one, NOT of IS NOT NULL and the list, so a NULL key
// stays in the DEFAULT partition.
func TestDefaultBoundCheckList(t *testing.T) {
	key := attachKey{strategy: statement.PartitionByList, columns: []attachKeyColumn{btreeColumn(`"region"`, "text")}}
	eu := attachBound{strategy: statement.PartitionByList, list: []boundValue{value(`CAST('eu' AS text)`)}}
	check, err := defaultBoundCheck(key, []attachBound{
		eu,
		{strategy: statement.PartitionByList, list: []boundValue{nullItem, value(`CAST('us' AS text)`)}},
	})
	require.NoError(t, err)
	assert.Equal(t, `NOT (("region" IS NULL OR "region" OPERATOR("pg_catalog".=) ANY (ARRAY[CAST('eu' AS text), CAST('us' AS text)])))`, check)

	check, err = defaultBoundCheck(key, []attachBound{eu})
	require.NoError(t, err)
	assert.Equal(t, `NOT ("region" IS NOT NULL AND "region" OPERATOR("pg_catalog".=) ANY (ARRAY[CAST('eu' AS text)]))`, check)
}

// With no other partition the DEFAULT partition's constraint is empty and
// any validated CHECK proves it; a hash parent takes no DEFAULT partition,
// partitions or not.
func TestDefaultBoundCheckNoPartitionsAndHash(t *testing.T) {
	check, err := defaultBoundCheck(attachKey{strategy: statement.PartitionByRange}, nil)
	require.NoError(t, err)
	assert.Equal(t, "true", check)

	_, err = defaultBoundCheck(attachKey{strategy: statement.PartitionByHash}, nil)
	require.ErrorIs(t, err, errAttachBoundUnprovable)
}
