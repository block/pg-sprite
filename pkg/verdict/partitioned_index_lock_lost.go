package verdict

// PartitionedIndexLockLost is what a partitioned table's index build left
// when its table lock was lost (invariant-violation). Without the lock
// nothing proves another run is excluded, so the build drops nothing, and
// every index it created that is still invalid stays. It is the
// machine-readable twin of the indexes the verdict's detail names.
type PartitionedIndexLockLost struct {
	// Remaining lists each index the build left, with the statement that
	// removes it. While a partitioned unique index among them remains,
	// every partition created later gets a valid copy of it that refuses
	// duplicate keys; running the same statement again finishes the build,
	// or Drop backs it out.
	Remaining []PartitionedIndexLeftover `json:"remaining,omitempty"`
	// Unverified is true when the build could not read back what it left,
	// so Remaining lists every index it had created and some may already
	// be gone.
	Unverified bool `json:"unverified,omitempty"`
}

// PartitionedIndexLeftover is one index a partitioned build left.
type PartitionedIndexLeftover struct {
	// Index is the index, schema-qualified with every identifier quoted.
	Index string `json:"index"`
	// Table is the table the index is on, schema-qualified the same way:
	// the partitioned table for its ON ONLY index, a sub-partitioned
	// partition for that partition's, or a leaf partition for the failed
	// build's own invalid index.
	Table string `json:"table"`
	// Drop is the exact statement that removes the index: DROP INDEX for an
	// ON ONLY index, DROP INDEX CONCURRENTLY for a leaf partition's invalid
	// index. Run it only once no build of the index is running.
	Drop string `json:"drop"`
}
