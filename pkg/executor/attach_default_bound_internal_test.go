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

// The DEFAULT partition's proof stands on the partitions it was rendered
// from. A partition detached and attached again under another bound keeps
// its OID, another partition can take a bound one gave up, and a partition
// put into a detach keeps both; each is a different set of partitions, so
// each changes the signature the attach step compares under its lock.
func TestAttachPartitionsSignatureChangesWithEachPartitionsBoundOIDAndDetach(t *testing.T) {
	rendered := attachPartitions{
		{oid: 16401, bound: "FOR VALUES FROM (1) TO (10)"},
		{oid: 16402, bound: "FOR VALUES FROM (20) TO (30)"},
	}
	reBounded := attachPartitions{
		{oid: 16401, bound: "FOR VALUES FROM (1) TO (5)"},
		{oid: 16402, bound: "FOR VALUES FROM (20) TO (30)"},
	}
	replaced := attachPartitions{
		{oid: 16403, bound: "FOR VALUES FROM (1) TO (10)"},
		{oid: 16402, bound: "FOR VALUES FROM (20) TO (30)"},
	}
	detaching := attachPartitions{
		{oid: 16401, bound: "FOR VALUES FROM (1) TO (10)", detachPending: true},
		{oid: 16402, bound: "FOR VALUES FROM (20) TO (30)"},
	}
	same := append(attachPartitions(nil), rendered...)

	assert.Equal(t, rendered.signature(), same.signature())
	assert.NotEqual(t, rendered.signature(), reBounded.signature(), "same OID, another bound")
	assert.NotEqual(t, rendered.signature(), replaced.signature(), "same bound, another OID")
	assert.NotEqual(t, rendered.signature(), detaching.signature(), "same OID and bound, detach pending")
}

// One DEFAULT bound against a bound of values is never the same bound,
// whichever side it is on, and two DEFAULT bounds are. No catalog read is
// needed to tell.
func TestSameAttachBoundComparesADefaultBoundOnlyWithADefaultBound(t *testing.T) {
	key := attachKey{strategy: statement.PartitionByRange, columns: []attachKeyColumn{btreeColumn(`"n"`, "integer")}}
	deflt := attachBound{strategy: statement.PartitionByRange, isDefault: true}
	ranged := attachBound{strategy: statement.PartitionByRange, lower: []boundValue{value("1")}, upper: []boundValue{value("10")}}

	for _, c := range []struct {
		name string
		a, b attachBound
		want bool
	}{
		{"default and default", deflt, deflt, true},
		{"default and range", deflt, ranged, false},
		{"range and default", ranged, deflt, false},
	} {
		same, err := sameAttachBound(t.Context(), nil, key, c.a, c.b)
		require.NoError(t, err, c.name)
		assert.Equal(t, c.want, same, c.name)
	}
}

// A DEFAULT partition's attach proves only the table it attaches: a target
// that also carries a proof for the parent's DEFAULT partition was built
// for another statement, and the step refuses it as an invariant violation.
func TestAttachPartitionTargetRefusesADefaultAttachWithADefaultPartitionProof(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE app.orders ATTACH PARTITION app.orders_rest DEFAULT`)
	require.NoError(t, err)
	target := attachPartitionTarget{
		st:         st,
		searchPath: []string{"app"},
		parentOID:  16400,
		bound:      attachProof{kind: attachProofBound, tableOID: 16410, schema: "app", table: "orders_rest", expr: "true"},
	}
	require.NoError(t, target.validate())

	target.deflt = attachProof{kind: attachProofDefault, tableOID: 16420, schema: "app", table: "orders_default", expr: "true"}
	require.ErrorIs(t, target.validate(), ErrInvariantViolation)
}
