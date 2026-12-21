package migrate

import (
	"errors"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// desiredRunRefusal classifies a planning error that refuses a desired-state
// run before anything executes: a role that lacks the access planning needs,
// such as CREATE on the database for the scratch schema, or a refusal of the
// file itself. ok is false for every other error.
func desiredRunRefusal(err error) (verdict.Refusal, bool) {
	if _, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		return insufficientPrivilegesRefusal(), true
	}
	return desiredPlanRefusal(err)
}

// desiredPlanRefusal classifies a planning error that refuses a desired
// file before anything executes: a table shape the planner cannot build, a
// change the diff does not derive, or a schema that does not exist. ok is
// false for every other error. DesiredFileRefusal answers only what
// executor.IsDesiredFileRefusal accepts, so a branch for an error outside
// executor.DesiredShapeSentinels and the diff's causes, as the schema
// branch is, must be added to that predicate and to
// TestIsDesiredFileRefusalAgreesWithTheRegistry's inputs too, or its
// verdict is never printed.
func desiredPlanRefusal(err error) (verdict.Refusal, bool) {
	if ref, ok := desiredShapeRefusal(err); ok {
		return ref, true
	}
	// A schema that does not exist, as a mistyped --schema names, is one
	// the environment must supply before anything can be planned in it.
	if errors.Is(err, preflight.ErrSchemaNotFound) {
		return verdict.Environmental(verdict.ReasonUnsupportedStatement), true
	}
	return unsupportedChangeRefusal(err)
}

// unsupportedChangeRefusal classifies a change the diff refused to derive,
// by the cause it names. ok is false for an error that is not a
// *schemadiff.UnsupportedChangeError, and for a cause outside
// schemadiff.UnsupportedCauses().
func unsupportedChangeRefusal(err error) (verdict.Refusal, bool) {
	refused, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	if !ok {
		return verdict.Refusal{}, false
	}
	return unsupportedCauseRefusal(refused.Cause)
}

// unsupportedCauseRefusal classifies one diff refusal cause. A storage
// parameter or identity sequence difference is a short catalog change the
// owner runs directly (ALTER TABLE ... SET, ALTER COLUMN ... SET) before
// declaring the result in the file, so it has no online-safety problem. A
// persistence or collation change rewrites the table or column, which the
// planner does not construct. The rest are shapes the diff does not derive:
// table identity (partitioning), row security on the table-only path,
// column forms the plan cannot carry, and an unnamed check whose next
// generated name the server would truncate.
//
// An enum type the file declares but the schema lacks is created once with
// CREATE TYPE, which locks no table, and a label the file replaced with a
// new one is renamed with ALTER TYPE ... RENAME VALUE: both are catalog
// changes the owner runs directly. So is a sequence the file declares but the
// schema lacks, and a live sequence whose parameters differ from its file,
// which ALTER SEQUENCE changes. A file that lists the live labels in another order asks for
// nothing PostgreSQL can do, so the file is corrected (by design). So is a
// file that names an object after the temporary name a replaced key's new
// index is built under: the object is renamed so the key can be replaced
// without a moment unenforced. A file that removes or changes an index a
// foreign key references is corrected too: the key is dropped or changed
// first, or the index is kept. So is a file that gives a new constraint the
// name of an index it renames: the rename lands in one change and the
// constraint in the next. So is one that gives a new constraint the name of
// a unique index whose key another index it builds takes over: that index
// is built in one change and the constraint added in the next. A
// name that holds another kind of type, or a relation that is not a
// sequence, would have to be replaced, which the planner does not construct.
//
// A desired partitions file whose parent does not exist, or is not a
// partitioned table, waits on the environment: the parent's own file creates
// it first. A partition the file would create beside a DEFAULT partition
// needs the write window only the imperative door accepts, a capability
// boundary here. A declared bound that overlaps a live partition's is
// rejected by PostgreSQL itself, so the file or the live layout changes.
func unsupportedCauseRefusal(cause schemadiff.UnsupportedCause) (verdict.Refusal, bool) {
	switch cause {
	case schemadiff.CauseStorageParameters, schemadiff.CauseColumnStorage, schemadiff.CauseIdentitySequence, schemadiff.CauseSerialSequenceType,
		schemadiff.CauseEnumTypeMissing, schemadiff.CauseEnumValueRemoved,
		schemadiff.CauseSequenceMissing, schemadiff.CauseSequenceChanged, schemadiff.CauseSequencePersistence:
		return verdict.NoOnlineSafetyProblem(verdict.ReasonUnsupportedStatement, verdict.OwnerDirectOperator), true
	case schemadiff.CauseEnumValueReordered, schemadiff.CauseReplacementIndexName, schemadiff.CauseReferencedIndex,
		schemadiff.CauseRenamedIndexName, schemadiff.CauseMovedUniqueRule, schemadiff.CausePartitionBoundOverlap,
		schemadiff.CauseSequenceOwned:
		return verdict.ByDesign(verdict.ReasonUnsupportedStatement), true
	case schemadiff.CausePartitionParentMissing, schemadiff.CausePartitionParentNotPartitioned:
		return verdict.Environmental(verdict.ReasonUnsupportedStatement), true
	case schemadiff.CausePersistence, schemadiff.CauseCollationChange:
		return rewriteRequiredRefusal(), true
	case schemadiff.CauseRowSecurity,
		schemadiff.CausePartitionKey,
		schemadiff.CausePartitionAttachment,
		schemadiff.CauseSerialDefault,
		schemadiff.CauseAddedColumnCollation,
		schemadiff.CauseIdentity,
		schemadiff.CauseGenerated,
		schemadiff.CauseGeneratedCheckName,
		schemadiff.CauseEnumTypeKind,
		schemadiff.CauseSequenceKind,
		schemadiff.CausePartitionParentDefault:
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), true
	case schemadiff.CauseExtensionMissing:
		// An extension the file declares but the database lacks is
		// installed by its plan; refused only where nothing plans it.
		return verdict.NoOnlineSafetyProblem(verdict.ReasonUnsupportedStatement, verdict.OwnerDirectOperator), true
	case schemadiff.CauseExtensionChanged:
		// Moving an installed extension or changing its version runs the
		// extension's own scripts (ALTER EXTENSION ... SET SCHEMA or
		// UPDATE), which the planner does not construct.
		return verdict.CapabilityBoundary(verdict.ReasonUnsupportedStatement), true
	case schemadiff.CauseExtensionUnavailable:
		// The server must offer the extension's files before anything
		// can install it.
		return verdict.Environmental(verdict.ReasonUnsupportedStatement), true
	case schemadiff.CauseExtensionRequiresMissing:
		// pg-sprite installs only what a file declares, so it never runs
		// CASCADE: each required extension is declared and converged
		// first.
		return verdict.ByDesign(verdict.ReasonUnsupportedStatement), true
	}
	return verdict.Refusal{}, false
}
