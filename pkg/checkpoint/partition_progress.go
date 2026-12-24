package checkpoint

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/block/pg-sprite/pkg/copier"
)

// PartitionProgress is one partition's place in the copy of a partition
// tree: the copier's landed frontier in that partition and whether its
// checksum has passed. A tree is copied and verified one partition at a
// time, so a resume continues each partition from its own frontier and
// skips the ones already verified.
type PartitionProgress struct {
	// Partition is the source partition's name in the tree's schema.
	Partition string
	// Watermark is the frontier landed in the partition; its zero value
	// means nothing has landed there yet.
	Watermark copier.Watermark
	// Verified reports that the partition's checksum has passed.
	Verified bool
}

// partitionProgressJSON is one entry of the partition_progress column. The
// watermark is a JSON null while nothing has landed, as the watermark
// column is NULL.
type partitionProgressJSON struct {
	Partition string `json:"partition"`
	Watermark *int64 `json:"watermark"`
	Verified  bool   `json:"verified"`
}

// validatePartitionProgress refuses progress the column cannot hold or a
// resume could not read back unambiguously: every entry names a partition,
// with no NUL character, which jsonb cannot hold, and no partition is
// listed twice. A partition is verified only once its whole key space has
// landed: a checksum counts only through the complete watermark (CO-1), and
// a resume skips a verified partition. A checkpoint that carries partition
// progress keeps its frontiers there alone, so its table-wide Watermark
// must be the zero value; two frontiers for one run would leave a resume to
// choose.
func validatePartitionProgress(progress []PartitionProgress, watermark copier.Watermark) error {
	if len(progress) == 0 {
		return nil
	}
	if watermark.Valid() {
		return fmt.Errorf("%w: a checkpoint with partition progress keeps no table-wide watermark", ErrInvalidCheckpoint)
	}
	seen := make(map[string]bool, len(progress))
	for _, p := range progress {
		if p.Partition == "" {
			return fmt.Errorf("%w: partition progress names an empty partition", ErrInvalidCheckpoint)
		}
		if strings.ContainsRune(p.Partition, 0) {
			return fmt.Errorf("%w: partition progress names a partition with a NUL character, which jsonb cannot hold", ErrInvalidCheckpoint)
		}
		if p.Verified && !p.Watermark.Complete() {
			return fmt.Errorf("%w: partition %s is verified before its whole key space landed", ErrInvalidCheckpoint, p.Partition)
		}
		if seen[p.Partition] {
			return fmt.Errorf("%w: partition progress lists partition %s twice", ErrInvalidCheckpoint, p.Partition)
		}
		seen[p.Partition] = true
	}
	return nil
}

// partitionProgressColumn renders progress for the nullable jsonb column:
// NULL for a run that keeps none, a plain table's, and otherwise a JSON
// array in the order the run lists its partitions, which jsonb keeps.
func partitionProgressColumn(progress []PartitionProgress) (json.RawMessage, error) {
	if len(progress) == 0 {
		return nil, nil
	}
	entries := make([]partitionProgressJSON, len(progress))
	for i, p := range progress {
		entries[i] = partitionProgressJSON{Partition: p.Partition, Verified: p.Verified}
		if p.Watermark.Valid() {
			value := p.Watermark.Value()
			entries[i].Watermark = &value
		}
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return nil, fmt.Errorf("encode partition progress: %w", err)
	}
	return encoded, nil
}

// decodePartitionProgress reads the column back beside the row's own
// table-wide watermark. NULL is no progress. A value Save could not have
// written — not an array of entries, or entries validatePartitionProgress
// would refuse beside that watermark — is an invariant violation, not a
// resume point.
func decodePartitionProgress(column []byte, watermark copier.Watermark) ([]PartitionProgress, error) {
	if len(column) == 0 {
		return nil, nil
	}
	var entries []partitionProgressJSON
	if err := json.Unmarshal(column, &entries); err != nil {
		return nil, fmt.Errorf("%w: partition progress: %w", ErrInvariantViolation, err)
	}
	progress := make([]PartitionProgress, len(entries))
	for i, e := range entries {
		progress[i] = PartitionProgress{Partition: e.Partition, Verified: e.Verified}
		if e.Watermark != nil {
			progress[i].Watermark = copier.NewWatermark(*e.Watermark)
		}
	}
	if err := validatePartitionProgress(progress, watermark); err != nil {
		return nil, fmt.Errorf("%w: stored %w", ErrInvariantViolation, err)
	}
	return progress, nil
}
