package verdict

// PartitionedBuild names which partitioned build a PartitionedIndexFault
// comes from.
type PartitionedBuild string

// PartitionedBuildKey is a partitioned table's key build (ADD PRIMARY KEY or
// ADD UNIQUE), which gives the parent nothing before its last step.
const PartitionedBuildKey PartitionedBuild = "key"

// PartitionedIndexFault is what a partitioned table's index build left when
// one partition's rows broke the index it was building there: duplicate
// values under a unique index, or an index expression raising on a row. It
// is the machine-readable twin of the partition and index the verdict's
// detail names, and its presence on a failed data-fault verdict is what
// tells that verdict apart from a copy-and-swap data fault (Abandoned) and
// from a native concurrent build's (FailedStep): there is no run to restart,
// so the remedy is to correct the rows and run the same statement again.
// A build that is not unique keeps the parent's invalid index and the
// partition indexes built before the stop, and the rerun resumes from them.
// A unique build cannot keep them, because PostgreSQL copies the parent's
// index onto every partition created later as a valid unique index, so it
// removes what it made (Unwound), and Remaining names what it could not.
// A partitioned table's key build (ADD PRIMARY KEY or ADD UNIQUE) whose
// partition's duplicate rows broke that partition's unique index carries the
// same fault. It gives the parent its constraint only in its last step, so a
// stop leaves nothing on the parent for a partition created later to
// inherit: it keeps the constraints of the partitions that got the key
// before the stop and the failed build's invalid index on Partition, with no
// constraint, and reports Unwound false with no Remaining. Build says which
// of the two builds stopped, since a key build's fault and the fault of an
// index build that is not unique have the same Unwound and Remaining.
type PartitionedIndexFault struct {
	// Build is PartitionedBuildKey for a partitioned key build, which left
	// nothing on the parent, and empty for a partitioned index build. An
	// engine from before this field writes neither.
	Build PartitionedBuild `json:"build,omitempty"`
	// Index is the partition's index whose build the rows broke,
	// schema-qualified with every identifier quoted, as DROP INDEX
	// CONCURRENTLY takes it (for example
	// "billing"."orders_id_uq_p16397"). The failed build leaves it invalid
	// under that name, unless the unique build removed it.
	Index string `json:"index"`
	// Partition is the partition Index sits on, whose rows broke it,
	// schema-qualified with every identifier quoted. A partition may live
	// in another schema than its parent, so it is the partition's own
	// schema. Empty when the run could not prove Index its own: the entry
	// is then placed on no table.
	Partition string `json:"partition,omitempty"`
	// Resumable is true when the run proved Index its own leftover: once
	// the rows are corrected, running the same statement again needs
	// nothing else. The rerun drops whatever of Index is left, builds it
	// again, and resumes from the partitions already done, or, after a
	// unique build removed everything (Unwound), builds the index from the
	// beginning. When false, Index is inspected before any removal
	// (docs/invalid-index-recovery.md), and the rerun follows once it is
	// dealt with.
	Resumable bool `json:"resumable"`
	// Unwound is true when a unique build removed every index it had made
	// before it stopped: the parent's index, with the partition indexes
	// attached to it, each sub-partitioned partition's index not yet
	// attached, and Index itself. Nothing is left for a partition created
	// later to inherit. False for a build that is not unique and for a key
	// build, which keep what they built, and for a unique build that could
	// not remove everything, which names what is left in Remaining.
	Unwound bool `json:"unwound"`
	// Remaining lists the indexes a unique build made and could not
	// remove when it stopped, each schema-qualified with every identifier
	// quoted: the parent's index, a sub-partitioned partition's index, or
	// Index. While the parent's index remains, every partition created
	// later gets a valid copy of it that refuses duplicate keys. Empty when
	// Unwound, for a build that is not unique, and for a key build.
	Remaining []string `json:"remaining,omitempty"`
}
