package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

// A key column of a domain over date keeps its two types apart: the proofs
// cast bound values to date, the base type, and the up-front probe casts
// them to app.ledger_day, the domain, so its CHECK is applied.
func TestAttachKeyColumnFromSplitsADomainIntoItsBaseAndKeyTypes(t *testing.T) {
	row := attachKeyColumnRow{attnum: 2, name: "day", typeSQL: "app.ledger_day", baseTypeSQL: "date", domain: true, relabeled: true}

	col, err := attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "day"})
	require.NoError(t, err)
	assert.Equal(t, "date", col.typeSQL)
	assert.Equal(t, "app.ledger_day", col.keyTypeSQL)
	assert.Equal(t, `"day"`, col.expr)
	assert.True(t, col.relabeled)
}

// A column that is not a domain casts to its own type in both places.
func TestAttachKeyColumnFromKeepsAPlainTypeForBoth(t *testing.T) {
	row := attachKeyColumnRow{attnum: 1, name: "region", typeSQL: "character varying(10)", baseTypeSQL: "character varying(10)", collatable: true}

	col, err := attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "region"})
	require.NoError(t, err)
	assert.Equal(t, "character varying(10)", col.typeSQL)
	assert.Equal(t, "character varying(10)", col.keyTypeSQL)
	assert.True(t, col.collatable)
}

// A char(5) key column the printed key names COLLATE "C" for compares as
// the server relabels it: cast to bpchar, its operator class's input type
// with no length modifier, under the collation the catalog records,
// schema-qualified and quoted. The same column with no COLLATE in its
// printed key compares as itself, under its own collation.
func TestAttachKeyColumnFromNamesAnExplicitCollation(t *testing.T) {
	row := attachKeyColumnRow{attnum: 1, name: "code", typeSQL: "character(5)", baseTypeSQL: "character(5)", collatable: true, collationSchema: "pg_catalog", collation: "C", opcintypeSQL: "bpchar"}

	col, err := attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "code", Collated: true})
	require.NoError(t, err)
	assert.Equal(t, `CAST("code" AS bpchar) COLLATE "pg_catalog"."C"`, col.compared)

	col, err = attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "code"})
	require.NoError(t, err)
	assert.Equal(t, `"code"`, col.compared)
}

// A range bound's sides are ordered under the key's collation whether the
// key names it or the column declares it, so both keys order under "C";
// a type with no collation orders with no COLLATE.
func TestAttachKeyColumnFromOrdersUnderTheKeysCollation(t *testing.T) {
	row := attachKeyColumnRow{attnum: 1, name: "name", typeSQL: "text", baseTypeSQL: "text", collatable: true, collationSchema: "pg_catalog", collation: "C"}

	for _, elem := range []statement.PartitionKeyElem{{Column: "name", Collated: true}, {Column: "name"}} {
		col, err := attachKeyColumnFrom(row, elem)
		require.NoError(t, err)
		assert.Equal(t, ` COLLATE "pg_catalog"."C"`, col.orderCollate)
	}

	col, err := attachKeyColumnFrom(attachKeyColumnRow{attnum: 1, name: "id", typeSQL: "bigint", baseTypeSQL: "bigint"}, statement.PartitionKeyElem{Column: "id"})
	require.NoError(t, err)
	assert.Empty(t, col.orderCollate)
}

// A printed key that names a COLLATE where the catalog records no collation
// for the key is a catalog the derivation does not understand, and fails
// closed.
func TestAttachKeyColumnFromFailsClosedOnACollateWithNoCatalogCollation(t *testing.T) {
	row := attachKeyColumnRow{attnum: 1, name: "name", typeSQL: "text", baseTypeSQL: "text", collatable: true}

	_, err := attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "name", Collated: true})
	require.ErrorIs(t, err, ErrInvariantViolation)
}

// A key expression that names a COLLATE or an operator class is refused:
// its printed text is not cut from the key, so there is no expression for
// the proof to compare.
func TestAttachKeyColumnFromRefusesAnExpressionWithACollateOrOperatorClass(t *testing.T) {
	row := attachKeyColumnRow{attnum: 0, typeSQL: "text", baseTypeSQL: "text", collatable: true, collationSchema: "pg_catalog", collation: "C"}

	for _, elem := range []statement.PartitionKeyElem{{Collated: true}, {OpClass: true}} {
		_, err := attachKeyColumnFrom(row, elem)
		require.ErrorIs(t, err, errAttachBoundUnprovable)
	}
}

// A domain over a composite type is refused as a composite key is, because
// IS NOT NULL on a row value tests every field.
func TestAttachKeyColumnFromRefusesADomainOverAComposite(t *testing.T) {
	row := attachKeyColumnRow{attnum: 2, name: "release", typeSQL: "app.release", baseTypeSQL: "app.version", domain: true, composite: true}

	_, err := attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "release"})
	require.ErrorIs(t, err, errAttachBoundUnprovable)
	assert.Equal(t, CodeAttachPartitionBoundUnprovable, OutcomeCode(err))
}
