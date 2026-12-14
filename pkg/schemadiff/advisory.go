package schemadiff

import (
	"encoding/json"
	"fmt"
)

// AdvisoryKind classifies an observation the diff made but could not turn
// into a change, so a consumer can act on it without parsing prose.
type AdvisoryKind string

// The advisory kinds a plan can carry. The first two describe an invalid
// index on a plain table — an unfinished concurrent build, abandoned or
// still running — which the diff never drops (see indexNeedsDrop). The third
// describes an enum label the desired file no longer lists, which
// PostgreSQL cannot drop. The last two describe a live partition a desired
// partitions file does not match, which the plan never drops or re-bounds.
const (
	// AdvisoryInvalidIndexRebuild marks an invalid index the desired
	// schema names, with the same or a different definition: the plan
	// carries its create-index, and that create cannot run as-is against
	// the occupied name. Completing the plan goes through the proven
	// removal path (executor.RebuildAbandonedIndex or the invalid-index
	// runbook), which renames and drops the entry only after proving it
	// abandoned.
	AdvisoryInvalidIndexRebuild AdvisoryKind = "invalid-index-rebuild"
	// AdvisoryInvalidIndexUndeclared marks an invalid index the desired
	// schema does not name: the diff plans no drop for it, so no statement
	// touches it and an empty plan is not evidence the table is clean. An
	// abandoned entry clears per the invalid-index runbook; a
	// build still running finishes on its own.
	AdvisoryInvalidIndexUndeclared AdvisoryKind = "invalid-index-undeclared"
	// AdvisoryEnumLabelKept marks a label of the live enum type that the
	// desired file no longer lists, with no new label in its place.
	// PostgreSQL cannot drop an enum label, so the label stays on the type,
	// no statement touches it, and rows can still hold it.
	AdvisoryEnumLabelKept AdvisoryKind = "enum-label-kept"
	// AdvisoryPartitionUndeclared marks a live partition of the parent that
	// the desired partitions file does not declare, such as one a
	// partition manager added at runtime. The plan never drops or detaches
	// a partition, so it stays and no statement touches it.
	AdvisoryPartitionUndeclared AdvisoryKind = "partition-undeclared"
	// AdvisoryPartitionBoundDiffers marks a partition the desired file
	// declares that the parent already has under that name, with another
	// bound, such as a catch-all a partition manager moved. The plan never
	// re-bounds a partition, so the live bound stays and no statement
	// touches it.
	AdvisoryPartitionBoundDiffers AdvisoryKind = "partition-bound-differs"
)

// AdvisoryKinds returns the closed set of AdvisoryKind values. It is part
// of the plan-report contract (docs/plan-report.md): the set changes only
// with a format_version bump, and a consumer that meets an unrecognized
// value must treat the advisory as unknown and surface it.
func AdvisoryKinds() []AdvisoryKind {
	return []AdvisoryKind{
		AdvisoryInvalidIndexRebuild,
		AdvisoryInvalidIndexUndeclared,
		AdvisoryEnumLabelKept,
		AdvisoryPartitionUndeclared,
		AdvisoryPartitionBoundDiffers,
	}
}

// Description renders the kind for an operator: what the diff observed and
// what completes the plan. Display only — consumers branch on the kind.
func (k AdvisoryKind) Description() string {
	switch k {
	case AdvisoryInvalidIndexRebuild:
		return "is an unfinished concurrent build (invalid) that the desired schema names; the planned create cannot run against the occupied name, and the plan completes only through the proven-removal path (executor.RebuildAbandonedIndex or the invalid-index runbook), which drops the entry after proving it abandoned"
	case AdvisoryInvalidIndexUndeclared:
		return "is an unfinished concurrent build (invalid) that the desired schema does not name; the diff never drops it, so no planned statement touches it and an empty plan does not mean the table is clean — clear an abandoned entry per the invalid-index runbook, or wait for a build still running to finish"
	case AdvisoryEnumLabelKept:
		return "is on the live enum type, but the desired file no longer lists it; PostgreSQL cannot drop an enum label, so it stays and rows can still hold it — stop writing it from the code that does"
	case AdvisoryPartitionUndeclared:
		return "is a live partition the desired partitions file does not declare; the plan never drops or detaches a partition, so it stays — expected when a partition manager adds partitions at runtime"
	case AdvisoryPartitionBoundDiffers:
		return "exists with another bound than the desired partitions file declares; the plan never re-bounds a partition, so the live bound stays — expected when a partition manager moves a catch-all partition at runtime"
	}
	return string(k)
}

// IsInvalidIndex reports whether the kind describes an invalid index.
func (k AdvisoryKind) IsInvalidIndex() bool {
	return k == AdvisoryInvalidIndexRebuild || k == AdvisoryInvalidIndexUndeclared
}

// IsPartition reports whether the kind describes a partition of a desired
// partitions file's parent.
func (k AdvisoryKind) IsPartition() bool {
	return k == AdvisoryPartitionUndeclared || k == AdvisoryPartitionBoundDiffers
}

// Advisory is one typed observation the diff made about the live table or
// enum type that produced no change: reported so a consumer sees what the
// plan declined to do, never acted on by the engine. The table or type is
// the report's.
type Advisory struct {
	// Kind classifies the observation.
	Kind AdvisoryKind `json:"kind"`
	// Index is the live index an invalid-index observation is about.
	Index string `json:"index,omitempty"`
	// Label is the live enum label an enum-label-kept observation is
	// about.
	Label string `json:"label,omitempty"`
	// Partition is the live partition a partition observation is about:
	// its name, schema-qualified when it lives outside the report's schema.
	Partition string `json:"partition,omitempty"`
	// Bound is the live partition's bound as the server prints it
	// (FOR VALUES ...), on both partition kinds.
	Bound string `json:"bound,omitempty"`
	// DesiredBound is the bound the desired file declares, as the server
	// prints it, on a partition-bound-differs observation.
	DesiredBound string `json:"desired_bound,omitempty"`
}

// MarshalJSON writes label on every enum-label-kept advisory, the empty label
// PostgreSQL accepts included, since the label is what the observation is
// about, and leaves it off the invalid-index kinds. The partition fields are
// written only when set, which is on the partition kinds alone.
func (a Advisory) MarshalJSON() ([]byte, error) {
	type wire struct {
		Kind         AdvisoryKind `json:"kind"`
		Index        string       `json:"index,omitempty"`
		Label        *string      `json:"label,omitempty"`
		Partition    string       `json:"partition,omitempty"`
		Bound        string       `json:"bound,omitempty"`
		DesiredBound string       `json:"desired_bound,omitempty"`
	}
	w := wire{Kind: a.Kind, Index: a.Index, Partition: a.Partition, Bound: a.Bound, DesiredBound: a.DesiredBound}
	if a.Kind == AdvisoryEnumLabelKept {
		w.Label = &a.Label
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("encode %s advisory: %w", a.Kind, err)
	}
	return raw, nil
}

// Subject renders what the advisory is about for an operator: the index by
// name, the enum label as the SQL literal a file lists it as, or the
// partition by name with its live bound, and the declared bound when it
// differs.
func (a Advisory) Subject() string {
	switch a.Kind {
	case AdvisoryEnumLabelKept:
		return "label " + quoteLiteral(a.Label)
	case AdvisoryPartitionUndeclared:
		return fmt.Sprintf("partition %q (%s)", a.Partition, a.Bound)
	case AdvisoryPartitionBoundDiffers:
		return fmt.Sprintf("partition %q (live %s; file %s)", a.Partition, a.Bound, a.DesiredBound)
	}
	return fmt.Sprintf("index %q", a.Index)
}

// Advisories reports every invalid index on a plain live table, in live
// index order, classified by whether the plan builds its name: desired names
// it, or it is the temporary name a changed index or key's replacement is
// built under, which a failed build leaves behind. These are the
// entries Diff observes and declines to drop; Diff's change list alone
// would discard the observation, so a caller reporting a plan pairs the two
// over the same models. A partitioned parent's invalid entries are not
// unfinished builds and produce no advisory.
func Advisories(live, desired Model) []Advisory {
	partitioned := live.PartitionKey != ""
	desiredIdx := indexesByName(desired.Indexes)
	replacements := replacementBuildNames(live, desired)
	var advisories []Advisory
	for _, ix := range live.Indexes {
		if !isUnfinishedBuild(partitioned, ix) {
			continue
		}
		kind := AdvisoryInvalidIndexUndeclared
		_, named := desiredIdx[ix.Name]
		_, replacement := replacements[ix.Name]
		if named || replacement {
			kind = AdvisoryInvalidIndexRebuild
		}
		advisories = append(advisories, Advisory{Kind: kind, Index: ix.Name})
	}
	return advisories
}

// replacementBuildNames names the temporary indexes the plan builds to
// replace a changed index or key constraint: one for each name that live and
// desired both hold with different definitions.
func replacementBuildNames(live, desired Model) map[string]struct{} {
	names := make(map[string]struct{})
	liveIdx := indexesByName(live.Indexes)
	for _, want := range desired.Indexes {
		if had, ok := liveIdx[want.Name]; ok && had.Def != want.Def {
			names[replacementIndexName(want.Name)] = struct{}{}
		}
	}
	liveCons := constraintsByName(live.Constraints)
	for _, want := range desired.Constraints {
		if had, ok := liveCons[want.Name]; ok && isKey(want) && had.Def != want.Def {
			names[replacementIndexName(want.Name)] = struct{}{}
		}
	}
	return names
}
