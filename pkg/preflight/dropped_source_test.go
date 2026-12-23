package preflight_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
)

// An OID of zero names no relation, so no relation bears it on any
// server: its absence proves nothing, and the check refuses it before it
// reads the catalog, here with no database to read. So do empty names,
// which derive no slot name.
func TestCheckSourceDroppedNeedsTheNamesAndANonzeroOID(t *testing.T) {
	_, err := preflight.CheckSourceDropped(t.Context(), nil, "public", "orders", 0)
	require.Error(t, err)
	assert.NotErrorIs(t, err, preflight.ErrSourceStands)

	_, err = preflight.CheckSourceDropped(t.Context(), nil, "", "orders", 16384)
	assert.Error(t, err)
	_, err = preflight.CheckSourceDropped(t.Context(), nil, "public", "", 16384)
	assert.Error(t, err)
}
