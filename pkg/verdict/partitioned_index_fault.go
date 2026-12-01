package verdict

// PartitionedIndexFault is what a partitioned table's index build left when
// one partition's rows broke the index it was building there: duplicate
// values under a unique index, or an index expression raising on a row. It
// is the machine-readable twin of the partition and index the verdict's
// detail names, and its presence on a failed data-fault verdict is what
// tells that verdict apart from a copy-and-swap data fault (Abandoned) and
// from a native concurrent build's (FailedStep): there is no run to restart,
// so the remedy is to correct the rows and run the same statement again.
// The build keeps the parent's invalid index and the partition indexes built
// before the stop either way.
type PartitionedIndexFault struct {
	// Index is the invalid index the failed build left under the partition
	// index's name, schema-qualified with every identifier quoted, as
	// DROP INDEX CONCURRENTLY takes it (for example
	// "billing"."orders_id_uq_p16397").
	Index string `json:"index"`
	// Partition is the partition Index sits on, whose rows broke it,
	// schema-qualified with every identifier quoted. A partition may live
	// in another schema than its parent, so it is the partition's own
	// schema. Empty when the run could not prove Index its own: the entry
	// is then placed on no table.
	Partition string `json:"partition,omitempty"`
	// Resumable is true when the run proved Index its own leftover: once
	// the rows are corrected, running the same statement again drops it,
	// builds it again, and resumes from the partitions already done. When
	// false, Index is inspected before any removal
	// (docs/invalid-index-recovery.md), and the rerun follows once it is
	// dealt with.
	Resumable bool `json:"resumable"`
}
