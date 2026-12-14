package verdict

// PartitionedIndexCleanup is what a partitioned table's index build that
// was stopped mid-build removed and left of the indexes it created: after a
// stop by its caller (cancelled-by-caller) or from outside
// (cancelled-externally), and after its table lock was lost
// (invariant-violation). It is the machine-readable twin of the indexes the
// verdict's detail names. A unique build stopped by its caller or from
// outside drops each ON ONLY index it created that no partition index is
// attached to, because PostgreSQL copies an invalid partitioned unique index
// onto every partition created later as a valid one; a build whose lock was
// lost drops nothing. It is a field of its own rather than part of
// PartitionedIndexFault, whose presence routes a verdict to "correct the
// rows, then rerun", which none of these stops is.
type PartitionedIndexCleanup struct {
	// Removed lists the indexes the build dropped after the stop, each
	// schema-qualified with every identifier quoted. Empty after a lost
	// lock, which drops nothing.
	Removed []string `json:"removed,omitempty"`
	// Remaining lists the indexes the build created that are still in
	// place, each with the statement that removes it. While a partitioned
	// unique index among them remains, every partition created later gets
	// a valid copy of it that refuses duplicate keys; running the same
	// statement again finishes the build, or Drop backs it out.
	Remaining []PartitionedIndexLeftover `json:"remaining,omitempty"`
	// Unverified is true when the build could not read back what it left
	// after a lost lock, so Remaining lists every index it had created and
	// some may already be gone.
	Unverified bool `json:"unverified,omitempty"`
}

// PartitionedIndexLeftover is one index a partitioned build created and left.
type PartitionedIndexLeftover struct {
	// Index is the index, schema-qualified with every identifier quoted.
	Index string `json:"index"`
	// Table is the table the index is on, schema-qualified the same way:
	// the partitioned table for its ON ONLY index, a sub-partitioned
	// partition for that partition's, or a leaf partition for the failed
	// build's own invalid index.
	Table string `json:"table"`
	// Drop is the exact statement that removes the index: DROP INDEX for a
	// partitioned table's ON ONLY index, DROP INDEX CONCURRENTLY for a leaf
	// partition's invalid index. Run it only once no build of the index is
	// running.
	Drop string `json:"drop"`
}
