package schemachange

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/progress"
)

// A reconcile answers a source changed under the stopped run with the
// cause the Runner's resume gives it, naming what the run leaves, and a
// row for another statement's shadow with the row's mismatch, naming what
// the run leaves too while the shadow is the one under the derived name.
func TestReconcileRowCheckBlamesAChangedSourceAsTheRunnerDoes(t *testing.T) {
	built, cp, _ := resumableShadow()
	r := &Reconciler{shadow: built}
	require.NoError(t, r.checkShadowRow(cp))

	altered := cp
	altered.SourceFingerprint = "sha256:altered"
	err := r.checkShadowRow(altered)
	assert.Equal(t, CauseResumeSourceChanged, RefusalCauseOf(err))
	standing, ok := errors.AsType[*StandingRunError](err)
	require.True(t, ok, "a changed source names what the run leaves")
	assert.Equal(t, HoldReplicationSlot, standing.Hold)

	other := cp
	other.SourceFingerprint, other.TargetFingerprint = "sha256:altered", "sha256:other"
	err = r.checkShadowRow(other)
	assert.Equal(t, CauseResumeRowMismatch, RefusalCauseOf(err))
	standing, ok = errors.AsType[*StandingRunError](err)
	require.True(t, ok, "a changed shadow under the row's name names what the run leaves")
	assert.Equal(t, HoldReplicationSlot, standing.Hold)

	renamed := cp
	renamed.ShadowTable = "_pgsprite_c200_other"
	err = r.checkShadowRow(renamed)
	assert.Equal(t, CauseResumeRowMismatch, RefusalCauseOf(err))
	_, ok = errors.AsType[*StandingRunError](err)
	assert.False(t, ok, "another shadow is not what a restart or a discard drops")
}

// The reconcile's clear of the shadow is bounded exactly as its pass is:
// the same lock_timeout and statement_timeout on every batch (LK-2) and
// the same chunker sizing every batch. A bound the clear did not carry
// would fall back to the copier's default and leave the operator's budget
// for the pass unenforced on the clear that precedes it. Workers, the
// clock and the tracker have no bearing on a clear that runs one batch at
// a time, times nothing, and reports no progress, and are left unset.
func TestClearOptionsCarryThePassBounds(t *testing.T) {
	pass := checksum.Options{
		LockTimeout:      1500 * time.Millisecond,
		StatementTimeout: 7 * time.Second,
		Chunker:          copier.ChunkerOptions{InitialRows: 50, MinRows: 25, MaxRows: 75, TargetChunkTime: 250 * time.Millisecond},
		Clock:            progress.WallClock{},
		RecopyAttempts:   4,
	}

	assert.Equal(t, copier.Options{
		LockTimeout:      1500 * time.Millisecond,
		StatementTimeout: 7 * time.Second,
		Chunker:          copier.ChunkerOptions{InitialRows: 50, MinRows: 25, MaxRows: 75, TargetChunkTime: 250 * time.Millisecond},
	}, clearOptions(pass))
}
