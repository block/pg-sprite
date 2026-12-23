package executor

import (
	"errors"
	"slices"

	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// This file holds the closed set of refusals of a desired file, in the
// lightest package that sees every sentinel in it, so a caller that does not
// import pkg/migrate, which carries the schema change runner, can tell a
// refused file from an operational failure. pkg/migrate's DesiredFileRefusal
// classifies the same set, and turns down every error IsDesiredFileRefusal
// does.

// DesiredFileSentinels is the closed set of whole-file refusals
// [statement.ParseDesiredFile] returns for a file the declarative front door
// does not admit, before anything is planned.
func DesiredFileSentinels() []error {
	return []error{
		statement.ErrMultipleCreateTables,
		statement.ErrDesiredPartitions,
		statement.ErrDisallowedStatement,
		statement.ErrEnumTypeAlone,
		statement.ErrEnumLabel,
		statement.ErrExtensionAlone,
		statement.ErrExtensionOption,
		statement.ErrPartitionsFileStatement,
		statement.ErrPartitionsParent,
		statement.ErrPartitionListedTwice,
		statement.ErrDesiredDefaultPartition,
		statement.ErrDesiredSubpartition,
		statement.ErrCreatePartitionShape,
		statement.ErrSequenceAlone,
		statement.ErrSequenceOption,
	}
}

// DesiredShapeSentinels is the closed set of desired-file shapes the planner
// refuses while it builds the desired table on the scratch schema: a CREATE
// TABLE that names a live parent, refused before the build runs; one that
// declares a constraint twice, which the build shows the server kept only
// once; an expression whose printed text never settles; a TABLESPACE on an
// index the partitioned index build would create, which that build does not
// honor; a statement of the file the server rejects as written; a foreign key
// into a schema the request does not let the plan reach; and an application's
// own object in a schema the request lists as an extension schema.
func DesiredShapeSentinels() []error {
	return []error{
		schemadiff.ErrDesiredPartitionOf,
		schemadiff.ErrDesiredInherits,
		schemadiff.ErrDesiredConstraintMerged,
		schemadiff.ErrExpressionUnsettled,
		schemadiff.ErrDesiredStatementRejected,
		schemadiff.ErrForeignKeySchemaNotAllowed,
		schemadiff.ErrNonExtensionObject,
		ErrPartitionedIndexTablespace,
	}
}

// IsDesiredFileRefusal reports whether err refuses a desired file before
// anything executes: a whole-file refusal from [statement.ParseDesiredFile]
// (one of [DesiredFileSentinels], where a disallowed statement must carry a
// kind the file does not admit), a shape the planner refuses (one of
// [DesiredShapeSentinels]), a change the diff does not derive (a
// [*schemadiff.UnsupportedChangeError] whose cause is one of
// [schemadiff.UnsupportedCauses]), or a schema that does not exist
// ([preflight.ErrSchemaNotFound]). A file that refuses several statements is
// a refusal only when every one of them is; one input error among them, such
// as a qualified name, makes the file an input error. Every other error is
// false: an input error such as a syntax error, a decline outside this set
// that the author also fixes by editing the file (a foreign key to a table
// that does not exist or into a system schema, a policy that reads its
// table back, an untyped [schemadiff.ErrUnsupportedChange]), and an
// operational failure alike. So false does not mean the error is worth
// retrying; a caller that refuses those declines keeps its own check for
// them.
func IsDesiredFileRefusal(err error) bool {
	refused, ok := errors.AsType[*statement.RefusedStatementsError](err)
	if !ok {
		return isDesiredStatementRefusal(err)
	}
	if len(refused.Refusals) == 0 {
		return false
	}
	for _, refusal := range refused.Refusals {
		if !isDesiredStatementRefusal(refusal) {
			return false
		}
	}
	return true
}

// isDesiredStatementRefusal reports whether err, the refusal of one statement
// or of the file as a whole, is a refusal of the desired file.
func isDesiredStatementRefusal(err error) bool {
	if isWholeFileRefusal(err) || isInSentinelSet(err, DesiredShapeSentinels()) {
		return true
	}
	if errors.Is(err, preflight.ErrSchemaNotFound) {
		return true
	}
	unsupported, ok := errors.AsType[*schemadiff.UnsupportedChangeError](err)
	if !ok {
		return false
	}
	return slices.Contains(schemadiff.UnsupportedCauses(), unsupported.Cause)
}

// isWholeFileRefusal reports whether err is one of DesiredFileSentinels. A
// disallowed statement counts only when it carries its kind and the kind is
// one a desired file does not admit.
func isWholeFileRefusal(err error) bool {
	if !isInSentinelSet(err, DesiredFileSentinels()) {
		return false
	}
	disallowed, ok := errors.AsType[*statement.DisallowedStatementError](err)
	if !ok {
		return !errors.Is(err, statement.ErrDisallowedStatement)
	}
	return desiredFileRefusesKind(disallowed.Kind)
}

// desiredFileRefusesKind reports whether a desired file refuses a statement
// of kind: it admits only its CREATE TABLE and its indexes.
func desiredFileRefusesKind(kind statement.Kind) bool {
	return kind != statement.KindCreateTable && kind != statement.KindCreateIndex
}

// isInSentinelSet reports whether err matches any sentinel in set.
func isInSentinelSet(err error, set []error) bool {
	for _, sentinel := range set {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}
