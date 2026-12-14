package schemadiff

import "fmt"

// UnsupportedCause names why [Diff], [IntrospectEnumType], [DiffEnumType],
// [IntrospectSequence], or [DiffSequence] refused to converge live onto
// desired. Every ErrUnsupportedChange they
// return is an *UnsupportedChangeError carrying one of [UnsupportedCauses],
// so a caller classifies the refusal by its cause and never by its message.
type UnsupportedCause string

const (
	// CauseRowSecurity refuses when the desired model carries row security, which a
	// table-only diff does not manage.
	CauseRowSecurity UnsupportedCause = "row-security"
	// CausePartitionKey refuses when live and desired disagree on the partition key.
	CausePartitionKey UnsupportedCause = "partition-key"
	// CausePartitionAttachment refuses when one side is a partition and the other is not.
	CausePartitionAttachment UnsupportedCause = "partition-attachment"
	// CausePersistence refuses when one side is unlogged and the other is not.
	CausePersistence UnsupportedCause = "persistence"
	// CauseStorageParameters refuses when live and desired declare different storage
	// parameters.
	CauseStorageParameters UnsupportedCause = "storage-parameters"
	// CauseSerialDefault refuses when a column to add or alter takes a sequence-backed
	// default, whose sequence the plan cannot create.
	CauseSerialDefault UnsupportedCause = "serial-default"
	// CauseAddedColumnCollation refuses when a column to add declares an explicit
	// collation, which the plan cannot carry.
	CauseAddedColumnCollation UnsupportedCause = "added-column-collation"
	// CauseCollationChange refuses when an existing column's collation differs.
	CauseCollationChange UnsupportedCause = "collation-change"
	// CauseColumnStorage refuses when an existing column's compression method
	// or storage mode differs.
	CauseColumnStorage UnsupportedCause = "column-storage"
	// CauseIdentity refuses when an existing column gains or loses identity, or a column
	// to add declares an identity the plan cannot express.
	CauseIdentity UnsupportedCause = "identity"
	// CauseIdentitySequence refuses when an identity's sequence declaration differs.
	CauseIdentitySequence UnsupportedCause = "identity-sequence"
	// CauseSerialSequenceType refuses when the sequence a serial column owns
	// would be of a different type than the desired column's serial creates.
	CauseSerialSequenceType UnsupportedCause = "serial-sequence-type"
	// CauseGenerated refuses when an existing column becomes or stops being generated,
	// changes between stored and virtual, or changes type while generated.
	CauseGenerated UnsupportedCause = "generated"
	// CauseGeneratedCheckName refuses when an unnamed check constraint needs
	// a generated name the server's numbering would truncate to fit the
	// identifier limit, which the plan does not reproduce.
	CauseGeneratedCheckName UnsupportedCause = "generated-check-name"
	// CauseEnumTypeMissing is IntrospectEnumType's report that the enum type a
	// desired enum type file declares does not exist in the schema. A plan
	// for the file creates the type in its place (CreateEnumType), so the
	// only diffplan plan that refuses with it is one whose request lists the
	// type in AlteredEnumTypes.
	CauseEnumTypeMissing UnsupportedCause = "enum-type-missing"
	// CauseEnumTypeKind refuses when the name a desired enum type file
	// declares holds a type that is not an enum.
	CauseEnumTypeKind UnsupportedCause = "enum-type-kind"
	// CauseEnumValueRemoved refuses when the live enum type carries a label
	// the desired file no longer lists and the file lists a new label in its
	// place, which may be a rename. A label the file dropped with nothing in
	// its place is not refused: it stays on the type, reported as an
	// AdvisoryEnumLabelKept.
	CauseEnumValueRemoved UnsupportedCause = "enum-value-removed"
	// CauseEnumValueReordered refuses when the desired file lists the live
	// enum type's labels in another order.
	CauseEnumValueReordered UnsupportedCause = "enum-value-reordered"
	// CauseReplacementIndexName refuses when a primary key or unique
	// constraint is replaced in place and the temporary name its new index
	// is built under is one the table already uses.
	CauseReplacementIndexName UnsupportedCause = "replacement-index-name"
	// CauseReferencedIndex refuses when a standalone index that a foreign
	// key references would be dropped, whether it is removed or changed, or
	// when a primary key or unique constraint a foreign key references would
	// be replaced: the foreign key depends on it, so PostgreSQL refuses the
	// drop.
	CauseReferencedIndex UnsupportedCause = "referenced-index"
	// CauseRenamedIndexName refuses when the desired table gives a new
	// constraint the name of a live index it renames: the index keeps its
	// rule only by being renamed, and the constraint cannot take the name
	// until it is.
	CauseRenamedIndexName UnsupportedCause = "renamed-index-name"
	// CauseMovedUniqueRule refuses when the desired table gives a new
	// constraint the name of a live unique index while another unique index
	// it builds takes over that index's key: the live index would be
	// dropped before the new one is built, leaving the key without a
	// unique rule while it builds.
	CauseMovedUniqueRule UnsupportedCause = "moved-unique-rule"
	// CauseExtensionMissing is IntrospectExtension's report that the
	// extension a desired extension file declares is not installed. A plan
	// for the file installs it in its place (CreateExtension).
	CauseExtensionMissing UnsupportedCause = "extension-missing"
	// CauseExtensionChanged refuses when the installed extension lives in
	// another schema, or is at another version, than its desired file
	// declares.
	CauseExtensionChanged UnsupportedCause = "extension-changed"
	// CauseExtensionUnavailable refuses when the server does not offer the
	// extension a desired extension file declares, or not at the declared
	// version (CheckExtensionAvailable).
	CauseExtensionUnavailable UnsupportedCause = "extension-unavailable"
	// CauseExtensionRequiresMissing refuses when the extension a desired
	// extension file declares requires another extension the database
	// lacks (CheckExtensionAvailable).
	CauseExtensionRequiresMissing UnsupportedCause = "extension-requires-missing"
	// CausePartitionParentMissing refuses a desired partitions file whose
	// parent the schema does not hold: the parent's own desired file
	// creates it first.
	CausePartitionParentMissing UnsupportedCause = "partition-parent-missing"
	// CausePartitionParentNotPartitioned refuses a desired partitions file
	// whose parent is a relation that is not a partitioned table, which no
	// partition can be created on.
	CausePartitionParentNotPartitioned UnsupportedCause = "partition-parent-not-partitioned"
	// CausePartitionParentDefault refuses a desired partitions file that
	// would create a partition of a parent with a DEFAULT partition: the
	// online attach opens a write window on the DEFAULT partition, which a
	// desired-state plan does not accept.
	CausePartitionParentDefault UnsupportedCause = "partition-parent-default"
	// CausePartitionBoundOverlap refuses a desired partitions file that
	// would create a partition whose bound overlaps a live partition's, or
	// another partition the plan creates: PostgreSQL rejects the attach.
	CausePartitionBoundOverlap UnsupportedCause = "partition-bound-overlap"
	// CauseSequenceMissing is IntrospectSequence's report that the sequence
	// a desired sequence file declares does not exist in the schema. A plan
	// for the file creates the sequence in its place (CreateSequence).
	CauseSequenceMissing UnsupportedCause = "sequence-missing"
	// CauseSequenceKind refuses when the name a desired sequence file
	// declares holds a relation that is not a sequence.
	CauseSequenceKind UnsupportedCause = "sequence-kind"
	// CauseSequencePersistence refuses when the live sequence a desired
	// sequence file declares is unlogged, which a file cannot declare.
	CauseSequencePersistence UnsupportedCause = "sequence-persistence"
	// CauseSequenceOwned refuses when a column owns the live sequence a
	// desired sequence file declares: a serial or identity column's
	// sequence, or one attached with OWNED BY, which its table's file
	// declares.
	CauseSequenceOwned UnsupportedCause = "sequence-owned"
	// CauseSequenceChanged refuses when the live sequence holds parameters
	// other than the ones its desired file declares.
	CauseSequenceChanged UnsupportedCause = "sequence-changed"
)

// UnsupportedCauses is the closed set of causes [Diff], [IntrospectEnumType],
// [DiffEnumType], [IntrospectSequence], [DiffSequence], and [PartitionChanges]
// refuse with.
func UnsupportedCauses() []UnsupportedCause {
	return []UnsupportedCause{
		CauseRowSecurity,
		CausePartitionKey,
		CausePartitionAttachment,
		CausePersistence,
		CauseStorageParameters,
		CauseSerialDefault,
		CauseAddedColumnCollation,
		CauseCollationChange,
		CauseColumnStorage,
		CauseIdentity,
		CauseIdentitySequence,
		CauseSerialSequenceType,
		CauseGenerated,
		CauseGeneratedCheckName,
		CauseEnumTypeMissing,
		CauseEnumTypeKind,
		CauseEnumValueRemoved,
		CauseEnumValueReordered,
		CauseReplacementIndexName,
		CauseReferencedIndex,
		CauseRenamedIndexName,
		CauseMovedUniqueRule,
		CauseExtensionMissing,
		CauseExtensionChanged,
		CauseExtensionUnavailable,
		CauseExtensionRequiresMissing,
		CausePartitionParentMissing,
		CausePartitionParentNotPartitioned,
		CausePartitionParentDefault,
		CausePartitionBoundOverlap,
		CauseSequenceMissing,
		CauseSequenceKind,
		CauseSequencePersistence,
		CauseSequenceOwned,
		CauseSequenceChanged,
	}
}

// UnsupportedChangeError is the change [Diff] refused, with its cause. It
// matches ErrUnsupportedChange through errors.Is.
type UnsupportedChangeError struct {
	Cause UnsupportedCause
	// SerialSequence names the sequence and types a CauseSerialSequenceType
	// refusal compared, so a consumer can word its own way to converge them.
	// It is nil for every other cause, and for a column whose sequence type
	// could not be read.
	SerialSequence *SerialSequenceType
	err            error
}

// SerialSequenceType is the difference a CauseSerialSequenceType refusal
// names: the sequence a serial column owns has one type, and the desired
// serial implies another.
type SerialSequenceType struct {
	// Column is the serial column's name.
	Column string
	// Sequence is the owned sequence's schema-qualified, quoted name, as the
	// refusal's ALTER SEQUENCE names it. It is ready to run as written, so a
	// consumer does not quote it again.
	Sequence string
	// Live is the live sequence's type.
	Live string
	// Desired is the sequence type the desired serial implies.
	Desired string
	// DesiredColumn is the desired column's type. It differs from Desired
	// when the file declares the sequence with a type of its own.
	DesiredColumn string
	// DesiredSerial is the serial shorthand the desired column declares,
	// such as bigserial, or "" when its sequence's type differs from the
	// column's, which no shorthand names.
	DesiredSerial string
	// Widens is true when Desired has a wider range than Live.
	Widens bool
	// ColumnRetyped is true when the desired column's type also differs from
	// the live column's. It says nothing about which side to change: when
	// the desired sequence type is narrower, the refusal keeps the live
	// sequence and asks for the file to declare the wider serial instead.
	ColumnRetyped bool
}

func (e *UnsupportedChangeError) Error() string {
	if e.err == nil {
		return ErrUnsupportedChange.Error() + ": " + string(e.Cause)
	}
	return e.err.Error()
}

func (e *UnsupportedChangeError) Unwrap() error {
	if e.err == nil {
		return ErrUnsupportedChange
	}
	return e.err
}

// unsupported returns the refusal for cause. format must wrap
// ErrUnsupportedChange with %w, so the message reads as it always has and the
// sentinel still matches.
func unsupported(cause UnsupportedCause, format string, args ...any) error {
	return &UnsupportedChangeError{Cause: cause, err: fmt.Errorf(format, args...)}
}
