package verdict

// PartitionedIndexCancel is what a partitioned unique index build did with
// its own ON ONLY indexes after it was stopped before it finished, by its
// caller or by a partition's build cancelled from outside. While one of them
// stands invalid, PostgreSQL gives every partition created or attached later
// a valid unique index cloned from it, so the build removes each one no
// partition index is attached to. It is the machine-readable twin of what
// the verdict's detail names: a host shows Kept and Remaining to say that
// such an index is still acting on new partitions. Every name is
// schema-qualified with every identifier quoted, as DROP INDEX takes it.
type PartitionedIndexCancel struct {
	// Removed lists the ON ONLY indexes the build removed after the stop.
	Removed []string `json:"removed,omitempty"`
	// Kept lists the ON ONLY indexes the build left on purpose because
	// partition indexes are attached under them: running the same
	// statement again resumes from them. DROP INDEX on one also drops every
	// partition index attached under it, discarding the work built before
	// the stop.
	Kept []string `json:"kept,omitempty"`
	// Remaining lists the ON ONLY indexes the build could not prove, lock,
	// or reach within its cleanup budget after the stop; the returned error
	// says why. Each is removed with DROP INDEX, or by a rerun that
	// finishes the build.
	Remaining []string `json:"remaining,omitempty"`
}
