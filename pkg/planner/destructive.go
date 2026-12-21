package planner

import "github.com/block/pg-sprite/pkg/statement"

// destructiveOp reports whether an operation shape discards live
// structure. A drop is destructive regardless of how it routes: a dropped
// column discards data, a dropped constraint discards a guarantee the
// schema was providing — and dropping NOT NULL discards exactly the same
// guarantee its constraint form would, so it is marked identically — and a
// dropped index discards a structure that is expensive to rebuild (and,
// for a unique index, the uniqueness guarantee). A detached partition
// takes its rows out of the table: they stay in a table of their own, but
// every query of the table stops reading them, and attaching it again scans
// it under a lock that blocks writes. Dropping a DEFAULT is
// deliberately not destructive: a default guarantees nothing about
// existing rows and is recreated by a metadata-only statement.
//
// Both front doors' destructive gates rest on this answer, and the core
// has no backstop for it (SAFETY.md), so a shape nobody has classified is
// treated as destructive: it is refused without the acknowledgement rather
// than run unguarded.
func destructiveOp(kind statement.OpKind) bool {
	destructive, _ := classifyDestructive(kind)
	return destructive
}

// DestructiveOpKinds returns every operation shape the planner marks
// destructive, in statement.OpKinds() order. The front door's
// irreversible-operations registry derives its operation entries from it,
// so this classification stays the only list of destructive shapes.
func DestructiveOpKinds() []statement.OpKind {
	var kinds []statement.OpKind
	for _, k := range statement.OpKinds() {
		if destructiveOp(k) {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// classifyDestructive is the explicit decision for every shape in
// statement.OpKinds(). classified is false only for a shape this switch
// does not name, which TestEveryOpKindIsClassifiedForDestructiveness
// rejects, so a shape added to the parser cannot ship without a decision.
func classifyDestructive(kind statement.OpKind) (destructive, classified bool) {
	switch kind {
	case statement.OpDropColumn,
		statement.OpDropConstraint,
		statement.OpDropIndex,
		statement.OpDropNotNull,
		statement.OpDetachPartition:
		return true, true
	case statement.OpUnrecognized,
		statement.OpCreateTable,
		statement.OpAddColumn,
		statement.OpAlterColumnType,
		statement.OpSetDefault,
		statement.OpDropDefault,
		statement.OpSetIdentity,
		statement.OpSetNotNull,
		statement.OpSetColumnOptions,
		statement.OpRenameColumn,
		statement.OpRenameTable,
		statement.OpRenameIndex,
		statement.OpSetSchema,
		statement.OpSetTablespace,
		statement.OpSetRelOptions,
		statement.OpAddConstraint,
		statement.OpValidateConstraint,
		statement.OpAttachPartition,
		statement.OpCreateIndex,
		statement.OpReindex,
		statement.OpAddEnumValue,
		statement.OpCreateEnumType,
		statement.OpCreateSequence,
		statement.OpCreateExtension:
		return false, true
	default:
		return true, false
	}
}
