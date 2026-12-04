package checkpoint

// BlockedWrites reports whether a row naming slotName and publicationName
// records a run that blocked the table's writes: such a run decodes no WAL,
// so its row names neither a slot nor a publication. The row, not the
// table's write fence, records the mode: a fence dropped or disabled by
// hand leaves the row as it was, and only a run that blocks writes too may
// continue it.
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
