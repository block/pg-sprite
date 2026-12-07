package verdict

// StandingRun is what a copy-and-swap run a refusal stopped, or refused to
// resume, leaves standing with its checkpoint row: the shadow it built, its
// hold on the source, and the phase its row stands in. None of it is
// released by the refusal; it stands until the run is resumed, where acting
// on the refusal's cause lets it go on, started over (--restart), or
// discarded (pg-sprite discard). It is the machine-readable twin of the
// leftovers the verdict's detail names, so a host can warn that a
// replication slot retains WAL, or that the source refuses writes, without
// parsing prose; the verdict's cause says whether the run can resume.
type StandingRun struct {
	// Shadow is the shadow table the run built, schema-qualified with every
	// identifier quoted, as DROP TABLE takes it (for example
	// "public"."_pgsprite_c74da4a21f58f903_new").
	Shadow string `json:"shadow"`
	// Hold is what keeps the stopped run's place on the source.
	Hold StandingHold `json:"hold"`
	// Slot is a live run's replication slot, which retains the server's WAL
	// until it is dropped, as pg_replication_slots names it. Absent when
	// Hold is StandingHoldWriteFence.
	Slot string `json:"slot,omitempty"`
	// Publication is a live run's publication, with its identifier quoted,
	// as DROP PUBLICATION takes it. Absent when Hold is
	// StandingHoldWriteFence.
	Publication string `json:"publication,omitempty"`
	// Phase is the phase the checkpoint row stands in, such as "copying",
	// "catching_up", or "verifying".
	Phase string `json:"phase"`
}

// StandingHold is the kind of hold a stopped copy-and-swap run keeps on its
// source.
type StandingHold string

const (
	// StandingHoldSlot is a live run's replication slot and publication;
	// the slot retains the server's WAL while it stands.
	StandingHoldSlot StandingHold = "slot"
	// StandingHoldWriteFence is the write fence of a run that blocked
	// writes (--block-writes), which refuses every write to the source with
	// SQLSTATE 55006 while it stands. Whether the catalog still shows it
	// enabled is the verdict's WritesBlocked.
	StandingHoldWriteFence StandingHold = "write-fence"
)
