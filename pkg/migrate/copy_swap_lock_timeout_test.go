package migrate

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/copier"
)

// The run's lock timeout reaches every step that locks the table, its
// shadow, or the retained source: the shadow-side steps (build, fence,
// gate, swapped-table inspection, old-table drop), the copy chunks, the
// verification chunks, the flushes of captured changes, and the cutover,
// so a run told to give way after one second does so at each of them.
func TestCopySwapLockTimeoutReachesEveryStep(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{LockTimeout: time.Second}.runOptions(logger)

	assert.Equal(t, time.Second, got.Shadow.LockTimeout, "shadow build, fence, gate, swapped-table inspection, old-table drop")
	assert.Equal(t, time.Second, got.Copier.LockTimeout, "copy chunks")
	assert.Equal(t, time.Second, got.Checksum.LockTimeout, "verification chunks")
	assert.Equal(t, time.Second, got.Applier.LockTimeout, "flushes of captured changes")
	assert.Equal(t, time.Second, got.Cutover.LockTimeout, "cutover attempts")
}

// An unset lock timeout leaves every step at its own default, so a host
// that sets none runs each step exactly as before.
func TestCopySwapUnsetLockTimeoutKeepsEachStepsDefault(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{}.runOptions(logger)

	assert.Zero(t, got.Shadow.LockTimeout)
	assert.Zero(t, got.Copier.LockTimeout)
	assert.Zero(t, got.Checksum.LockTimeout)
	assert.Zero(t, got.Applier.LockTimeout)
	assert.Zero(t, got.Cutover.LockTimeout)
}

// A lock timeout the host set on Copier keeps bounding the copy chunks,
// since Copier is the host's sizing of the copy; the run's lock timeout
// still reaches every other step.
func TestCopySwapCopierLockTimeoutKeepsTheCopyChunks(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	got := CopySwapOptions{
		LockTimeout: time.Second,
		Copier:      copier.Options{LockTimeout: 5 * time.Second},
	}.runOptions(logger)

	assert.Equal(t, 5*time.Second, got.Copier.LockTimeout)
	assert.Equal(t, time.Second, got.Shadow.LockTimeout)
	assert.Equal(t, time.Second, got.Checksum.LockTimeout)
	assert.Equal(t, time.Second, got.Applier.LockTimeout)
	assert.Equal(t, time.Second, got.Cutover.LockTimeout)
}
