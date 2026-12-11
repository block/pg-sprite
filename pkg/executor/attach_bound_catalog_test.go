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

// A key column the printed key names COLLATE "C" for compares under the
// collation the catalog records, schema-qualified and quoted; the same
// column with no COLLATE in its printed key compares under its own.
func TestAttachKeyColumnFromNamesAnExplicitCollation(t *testing.T) {
	row := attachKeyColumnRow{attnum: 1, name: "name", typeSQL: "text", baseTypeSQL: "text", collatable: true, collationSchema: "pg_catalog", collation: "C"}

	col, err := attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "name", Collated: true})
	require.NoError(t, err)
	assert.Equal(t, ` COLLATE "pg_catalog"."C"`, col.collate)

	col, err = attachKeyColumnFrom(row, statement.PartitionKeyElem{Column: "name"})
	require.NoError(t, err)
	assert.Empty(t, col.collate)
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
