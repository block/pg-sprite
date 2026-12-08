package migrate

import (
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/refusal"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// This file is the copy-and-swap half of the front door's refusal registry
// (docs/refusal-classes.md): the two closed cause sets the route can refuse
// with — the preflight's shape and environment causes, and the shadow
// operations' fail-closed causes — each mapped onto one verdict refusal under
// ReasonCopyAndSwapRefused. The cause rides on the verdict unchanged, so an
// importer that already switches on the route's own vocabulary keeps doing
// so; the class is the route's class, converted token for token. Both
// mappings are total over their set and fail closed outside it, and
// TestRefusalRegistryIsComplete walks both sets.

// copySwapNotEnabledRefusal: the statement routes to copy-and-swap and the
// policy has not opened the route (CopySwapOptions.Enabled). The route is
// in preview, so the boundary is the engine's: the same statement runs
// once the caller opts in, and a release that opens the route by default
// lifts the refusal for every caller. Minted on both front doors before
// the route's preflight runs or anything is written; the front door's own
// target resolution and planning have already read the catalog by then.
func copySwapNotEnabledRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonCopyAndSwapRefused).
		WithCause(verdict.CauseCopyAndSwapNotEnabled)
}

// partitionedIndexRebuildRefusal: the statement routes to a closed
// copy-and-swap only because it retypes a column of a partitioned parent
// that a partitioned index reads (planner.Decision.RebuildsPartitionedIndexes).
// Opening the route would end in its partitioned-parent refusal, so the
// cause names the change's own boundary instead of the route's flag. The
// engine has no route that runs the change online, so the class is a
// capability boundary, as for the closed route it narrows. When every such
// index is plain (preflight.PartitionedIndex.Droppable), the change runs
// once they are dropped in a run of their own; a unique index or a
// constraint's index leaves only the locked --force run. Minted where
// copySwapNotEnabledRefusal is, before anything is written.
func partitionedIndexRebuildRefusal() verdict.Refusal {
	return verdict.CapabilityBoundary(verdict.ReasonCopyAndSwapRefused).
		WithCause(verdict.CausePartitionedIndexRebuild)
}

// copySwapRunStoppedRefusal: the table has a copy-and-swap run stopped
// short of done, and the statement is not the one it records, or (on the
// desired-state door) the plan is empty and has none to run. Running
// another statement would change the table under the stopped run — before
// its swap, a source its shadow no longer describes; after it, a table
// whose retained source and checkpoint row nothing would finish. The state
// on the server has to change, by finishing or discarding the stopped run,
// so the class is environmental. Minted on both front doors before
// anything is executed.
func copySwapRunStoppedRefusal() verdict.Refusal {
	return verdict.Environmental(verdict.ReasonCopyAndSwapRefused).
		WithCause(verdict.CauseCopyAndSwapRunStopped)
}

// copySwapPreflightRefusal classifies a copy-and-swap preflight cause by the
// class the cause declares for itself (docs/refusal-classes.md). ok is false
// for a cause outside preflight.CopySwapRefusalCauses(), which declares no
// class.
func copySwapPreflightRefusal(cause preflight.CopySwapRefusalCause) (verdict.Refusal, bool) {
	r, ok := refusalOfClass(cause.Class())
	if !ok {
		return verdict.Refusal{}, false
	}
	return r.WithCause(verdict.Cause(cause)), true
}

// shadowRefusal classifies a shadow operation's refusal cause by the class
// the cause declares for itself. ok is false for a cause outside
// schemachange.RefusalCauses(), which declares no class.
func shadowRefusal(cause schemachange.RefusalCause) (verdict.Refusal, bool) {
	r, ok := refusalOfClass(cause.Class())
	if !ok {
		return verdict.Refusal{}, false
	}
	return r.WithCause(verdict.Cause(cause)), true
}

// refusalOfClass mints the copy-and-swap verdict refusal for a core refusal
// class. The core's class vocabulary and the verdict contract's are kept
// apart so the core never imports the renderer; the tokens are the contract
// between them, and this is where one becomes the other. ok is false for
// the zero class and for a token the verdict contract does not name.
func refusalOfClass(class refusal.Class) (verdict.Refusal, bool) {
	switch class {
	case refusal.ClassCapabilityBoundary:
		return verdict.CapabilityBoundary(verdict.ReasonCopyAndSwapRefused), true
	case refusal.ClassByDesign:
		return verdict.ByDesign(verdict.ReasonCopyAndSwapRefused), true
	case refusal.ClassEnvironmental:
		return verdict.Environmental(verdict.ReasonCopyAndSwapRefused), true
	case refusal.ClassInvariantViolation:
		return verdict.InvariantViolation(verdict.ReasonCopyAndSwapRefused), true
	default:
		return verdict.Refusal{}, false
	}
}
