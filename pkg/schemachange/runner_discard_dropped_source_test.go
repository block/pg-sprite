package schemachange

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/preflight"
)

// A row whose shadow proof records no source OID proves nothing about the
// source: an OID of zero names no relation, so no relation bearing it does
// not mean the source was dropped. The check reads it as not dropped
// before it takes a transaction, here with no database to read, so the
// discard refuses the empty publication rather than take it. No run writes
// such a row; the guard keeps an edited one from proving a drop.
func TestRecordedSourceDroppedReadsAProofWithNoSourceOIDAsNotDropped(t *testing.T) {
	proof, err := json.Marshal(Proof{Schema: "public", SourceTable: "orders", ShadowOID: 16390})
	require.NoError(t, err)
	cp := checkpoint.Checkpoint{Schema: "public", Table: "orders", SlotName: "pgsprite_orders", ShadowProof: proof}

	source, dropped, err := (&Runner{}).recordedSourceDropped(t.Context(), nil, nil, cp)
	require.NoError(t, err)
	assert.False(t, dropped)
	assert.Equal(t, preflight.DroppedSource{}, source)
}
