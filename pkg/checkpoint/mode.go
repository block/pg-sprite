package checkpoint

// BlockedWrites reports whether a row naming slotName and publicationName
// names what a run that blocked the table's writes names: such a run
// decodes no WAL, so its row names neither a slot nor a publication. The
// row, not the table's write fence, records the mode: a fence dropped or
// disabled by hand leaves the row as it was, and only a run that blocks
// writes too may continue it. A row that also stands in a phase only a
// run that streams writes enters records neither mode (RowMode).
func BlockedWrites(slotName, publicationName string) bool {
	return slotName == "" && publicationName == ""
}

// StreamedWrites reports whether a row naming slotName and publicationName
// records a run that streamed the table's writes through a replication
// slot: such a run's row names both the slot and the publication it made.
// A row that names one and not the other records neither mode.
func StreamedWrites(slotName, publicationName string) bool {
	return slotName != "" && publicationName != ""
}

// Decoding reports whether the phase is one only a run that streams the
// table's writes enters.
func (p Phase) Decoding() bool {
	return p == PhaseCatchingUp || p == PhaseReconciling
}

// Mode is the kind of run a checkpoint row records, which decides the only
// kind of run that may continue it (ST-3).
type Mode uint8

const (
	// ModeNeither is a row no run writes: it names one of the slot and
	// the publication and not the other, or names neither in a phase only
	// a run that streams writes enters. No resume continues it.
	ModeNeither Mode = iota
	// ModeBlockedWrites is a row a run that blocked the table's writes
	// wrote; only a run that blocks writes continues it.
	ModeBlockedWrites
	// ModeStreamedWrites is a row a run that streamed the table's writes
	// wrote; only a run that streams writes continues it.
	ModeStreamedWrites
)

// RowMode is the mode of a row naming slotName and publicationName in
// phase. The schema change Runner admits a resume by it, and status names
// the resume a stopped run takes by it.
func RowMode(slotName, publicationName string, phase Phase) Mode {
	switch {
	case StreamedWrites(slotName, publicationName):
		return ModeStreamedWrites
	case BlockedWrites(slotName, publicationName) && !phase.Decoding():
		return ModeBlockedWrites
	default:
		return ModeNeither
	}
}

// Mode is the row's mode (RowMode). A phase this engine does not know,
// which a newer engine left, is judged by the slot and publication alone.
func (u Unfinished) Mode() Mode {
	phase, err := parsePhase(u.Phase)
	if err != nil {
		phase = 0
	}
	return RowMode(u.SlotName, u.PublicationName, phase)
}
