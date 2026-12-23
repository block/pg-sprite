package decode_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The drop and the check of a dropped source's publication derive the name
// they act on from the proof. The zero proof, which
// preflight.CheckSourceDropped never mints, names no table, so both refuse
// it as an invariant violation before they read or drop anything, here
// with no database to reach.
func TestDroppedSourceDropAndCheckRefuseTheZeroProof(t *testing.T) {
	err := decode.DropSlotOfDroppedSource(t.Context(), dbconn.Config{}, nil, preflight.DroppedSource{})
	assert.ErrorIs(t, err, decode.ErrInvariantViolation)

	err = decode.CheckPublicationDroppableOfDroppedSource(t.Context(), nil, preflight.DroppedSource{})
	assert.ErrorIs(t, err, decode.ErrInvariantViolation)
}
