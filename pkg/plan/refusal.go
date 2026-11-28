package plan

import (
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file is the plan-side half of the refusal classification registry
// (docs/refusal-classes.md): the keys that travel with a planned statement.
// A class is a property of the typed cause where one exists and of the
// refusal site where none does; nothing is derived from the reason string.
// The front-door half — statement kinds, admission sentinels, and the
// imperative sites — lives in pkg/migrate, and its completeness test covers
// both halves against the production closed sets.

// CreateShapeRefusal classifies the create path's shape refusal of a
// statement in a greenfield plan. The closed key set is
// executor.CreateShapeCauses(); ok is false for a cause outside it, which
// callers treat as an invariant violation rather than classify.
func CreateShapeRefusal(cause executor.CreateShapeCause) (verdict.Refusal, bool) {
	switch cause {
	case executor.CreateShapePartitionOf,
		executor.CreateShapeInherits,
		executor.CreateShapeLike,
		executor.CreateShapeOfType,
		executor.CreateShapeUnsupportedKind:
		// Shapes outside the absence proof the engine could mint later.
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), true
	case executor.CreateShapeIfNotExists,
		executor.CreateShapeDuplicateName,
		executor.CreateShapeConcurrently,
		executor.CreateShapePublishedWithoutKey:
		// Permanent decisions with a deliberate path the detail names.
		return verdict.ByDesign(verdict.ReasonUnsupportedStatement), true
	case executor.CreateShapeMultipleOperations:
		// The statement and operation parse boundaries disagree: a state
		// this build should not produce.
		return verdict.InvariantViolation(verdict.ReasonUnsupportedStatement), true
	default:
		return verdict.Refusal{}, false
	}
}

// PartitionRefusal classifies a partitioned-parent refusal by its cause. The
// closed key set is preflight.PartitionRefusalCauses(); ok is false outside
// it. The causes span three classes, which is why the plan carries the
// cause rather than a bare refused flag. The refusal keeps its typed cause,
// so every consumer of the proof — both front doors and the accepted-blocking
// eligibility registry — reads one narrowing instead of re-deriving it from
// the preflight error.
func PartitionRefusal(cause preflight.PartitionRefusalCause) (verdict.Refusal, bool) {
	switch cause {
	case preflight.PartitionCauseConcurrentIndexBuild:
		// The partition-aware concurrent index flow is a planned capability.
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedPartitionedParent).
			WithCause(verdict.CauseParentConcurrentIndexBuild), true
	case preflight.PartitionCauseBlockingIndexBuild:
		// Refusing the blocking substitute is the policy half of the same gap.
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedPartitionedParent).
			WithCause(verdict.CauseParentBlockingIndexBuild), true
	case preflight.PartitionCauseIndexAdoption:
		// No supported PostgreSQL version adopts an index as a constraint on
		// a partitioned parent; waiting for an engine release waits for nothing.
		return verdict.ByDesign(verdict.ReasonUnsupportedPartitionedParent).
			WithCause(verdict.CauseParentIndexAdoption), true
	case preflight.PartitionCauseNotValidForeignKey:
		// The same statement runs on a newer server; the unblocking action is
		// a server upgrade, not an engine release.
		return verdict.Environmental(verdict.ReasonUnsupportedPartitionedParent).
			WithCause(verdict.CauseParentNotValidForeignKey), true
	case preflight.PartitionCauseConcurrentIndexDrop:
		// No supported PostgreSQL version drops a partitioned index
		// concurrently; the drop PostgreSQL accepts is the plain, blocking one.
		return verdict.ByDesign(verdict.ReasonUnsupportedPartitionedParent).
			WithCause(verdict.CauseParentConcurrentIndexDrop), true
	default:
		return verdict.Refusal{}, false
	}
}

// RouteRefusal classifies a routed statement the planner has no safe path
// for: an admitted ALTER TABLE operation with no route. The key is the site.
func RouteRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)
}

// ChangedForeignKeyRefusal classifies the desired-state drop of a foreign key
// changed under the same name where the add cannot share its statement. The
// plan keeps the statement, so the diff stays visible while execution
// refuses it.
func ChangedForeignKeyRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonDeclarativeForeignKey).
		WithCause(verdict.CauseChangedForeignKey)
}

// ColumnFirstForeignKeyRefusal classifies the desired-state drop of a
// foreign key that a plan changing its columns first runs ahead of the key it
// adds or validates. The plan keeps the statement, so the diff stays visible
// while execution refuses it.
func ColumnFirstForeignKeyRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonDeclarativeForeignKey).
		WithCause(verdict.CauseColumnFirstForeignKey)
}

// UndeclarableForeignKeyRefusal classifies the desired-state drop of a
// foreign key a desired file cannot declare. The plan keeps the statement,
// so the diff stays visible while execution refuses it.
func UndeclarableForeignKeyRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonDeclarativeForeignKey).
		WithCause(verdict.CauseUndeclarableForeignKey)
}

// DestructiveChangeRefusal classifies a change that would discard live data
// or structure: desired-state admission of a destructive plan, and an
// imperative destructive statement without the destructive acknowledgement.
// Both front doors share it, so they report one contract.
func DestructiveChangeRefusal() verdict.Refusal {
	return verdict.ByDesign(verdict.ReasonDestructiveChange)
}

// RowSecurityReviewRefusal keeps policy deltas review-only in diff output.
func RowSecurityReviewRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement)
}

// RowSecurityMissingTableRefusal classifies an absent RLS target in preview
// and apply. The operator must create the table before managing its policies.
func RowSecurityMissingTableRefusal() verdict.Refusal {
	return verdict.Environmental(verdict.ReasonUnsupportedStatement)
}
