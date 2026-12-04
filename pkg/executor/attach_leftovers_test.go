package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fresh list the drop reads under the lock: the bound proof, still NOT
// VALID, on orders_2027, and the DEFAULT partition's validated proof.
func freshAttachLeftovers() []attachLeftover {
	return []attachLeftover{
		{proof: attachProof{kind: attachProofBound, tableOID: 10, schema: "app", table: "orders_2027", expr: "(placed_on >= '2027-01-01'::date)"}},
		{proof: attachProof{kind: attachProofDefault, tableOID: 11, schema: "app", table: "orders_default", expr: "(NOT (placed_on >= '2027-01-01'::date))"}, validated: true},
	}
}

// Each kind of proof is reported in the leftovers' own vocabulary, which
// spells the NOT NULL helper not-null-helper, where a step says not-null.
func TestAttachLeftoverReportNamesEachKindInTheLeftoversVocabulary(t *testing.T) {
	helper := attachLeftover{proof: attachProof{kind: attachProofNotNull, schema: "app", table: "orders_2027", expr: "(region IS NOT NULL)"}}
	fresh := append(freshAttachLeftovers(), helper)

	assert.Equal(t, AttachLeftover{Kind: "bound-proof", Schema: "app", Table: "orders_2027", Constraint: fresh[0].proof.name(), Validated: false}, fresh[0].report())
	assert.Equal(t, AttachLeftover{Kind: "default-proof", Schema: "app", Table: "orders_default", Constraint: fresh[1].proof.name(), Validated: true}, fresh[1].report())
	assert.Equal(t, AttachLeftover{Kind: "not-null-helper", Schema: "app", Table: "orders_2027", Constraint: fresh[2].proof.name(), Validated: false}, fresh[2].report())
}

// The host's entry is found by its kind, table, and name, and whether it is
// validated comes from the fresh list: an entry the host still thinks NOT
// VALID is found as the validated proof the fresh list reads.
func TestFindAttachLeftoverTakesValidatedFromTheFreshList(t *testing.T) {
	fresh := freshAttachLeftovers()
	want := fresh[1].report()
	want.Validated = false

	got, found := findAttachLeftover(fresh, want)
	require.True(t, found)
	assert.Equal(t, fresh[1], got)
	assert.True(t, got.report().Validated)
}

// An entry that names the bound proof's constraint but another kind, or
// another table, is not the leftover the fresh list has, so it is not found
// and the drop goes on to check whether something else holds its name.
func TestFindAttachLeftoverDoesNotMatchAnotherKindOrTable(t *testing.T) {
	fresh := freshAttachLeftovers()
	bound := fresh[0].report()

	otherKind := bound
	otherKind.Kind = AttachLeftoverNotNullHelper
	_, found := findAttachLeftover(fresh, otherKind)
	assert.False(t, found, "another kind")

	otherTable := bound
	otherTable.Table = "orders_2028"
	_, found = findAttachLeftover(fresh, otherTable)
	assert.False(t, found, "another table")

	otherSchema := bound
	otherSchema.Schema = "archive"
	_, found = findAttachLeftover(fresh, otherSchema)
	assert.False(t, found, "another schema")
}
