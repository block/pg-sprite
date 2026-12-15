// Package statement parses SQL through the real PostgreSQL grammar
// (wasilibs/go-pgquery, Wasm libpg_query) and reports the facts the engine's
// front door needs. In Phase 1 that is a statement-type gate only: which kind
// of statement this is and, for ALTER TABLE, which table it targets. No
// schema model, no classification.
//
// Two canonical forms coexist deliberately: this package's deparser prints
// grammar-canonical SQL (e.g. varchar(50)) for formatting, while
// pkg/schemadiff models carry server-decompiled text (character
// varying(50)) for comparison. The two canons never mix: models only ever
// compare server output against server output, and deparser output must not
// feed a model comparison or a schema fingerprint.
package statement

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// Kind is the statement-type bucket the Phase 1 gate branches on.
type Kind int

// The kinds the gate distinguishes. Everything the engine does not recognize
// as one of the named kinds is KindOther and is refused by the front door.
const (
	KindOther Kind = iota
	KindAlterTable
	KindCreateIndex
	KindDropIndex
	KindReindex
	KindCreateTable
	KindDataChange
	KindProvisioning
	KindCatalogWork
	// KindRenameIndex is ALTER INDEX ... RENAME TO. It names an index, not
	// a table, so it carries the index as its IndexRelation and no table
	// target.
	KindRenameIndex
	// KindAddEnumValue is ALTER TYPE ... ADD VALUE. It names an enum type,
	// not a table, so it carries the type as its EnumType and no table
	// target.
	KindAddEnumValue
	// KindCreateEnumType is CREATE TYPE ... AS ENUM. It names a type, not
	// a table, so it carries the type as its EnumType and no table target.
	KindCreateEnumType
	// KindCreateExtension is a plain CREATE EXTENSION: without IF NOT
	// EXISTS or CASCADE. An extension is named by the database alone, not
	// by a schema, so it carries the extension as its Extension and no
	// table target. Every other CREATE EXTENSION is KindCatalogWork.
	KindCreateExtension
	// KindCreateSequence is a plain CREATE SEQUENCE: permanent, without
	// IF NOT EXISTS or OWNED BY, named by at most a schema and a name. It
	// names a sequence, not a table, so it carries the sequence as its
	// Sequence and no table target. Every other CREATE SEQUENCE is
	// KindCatalogWork.
	KindCreateSequence
)

// Kinds returns the closed set of statement kinds, KindOther first. The
// front door's refusal classification registry walks it to prove every kind
// it does not admit is classified.
func Kinds() []Kind {
	return []Kind{
		KindOther,
		KindAlterTable,
		KindCreateIndex,
		KindDropIndex,
		KindReindex,
		KindCreateTable,
		KindDataChange,
		KindProvisioning,
		KindCatalogWork,
		KindRenameIndex,
		KindAddEnumValue,
		KindCreateEnumType,
		KindCreateExtension,
		KindCreateSequence,
	}
}

// String returns the human-readable name of the kind.
func (k Kind) String() string {
	switch k {
	case KindAlterTable:
		return "ALTER TABLE"
	case KindCreateIndex:
		return "CREATE INDEX"
	case KindDropIndex:
		return "DROP INDEX"
	case KindReindex:
		return "REINDEX"
	case KindCreateTable:
		return "CREATE TABLE"
	case KindDataChange:
		return "data change"
	case KindProvisioning:
		return "provisioning"
	case KindCatalogWork:
		return "catalog work"
	case KindRenameIndex:
		return "ALTER INDEX RENAME"
	case KindAddEnumValue:
		return "ALTER TYPE ADD VALUE"
	case KindCreateEnumType:
		return "CREATE TYPE AS ENUM"
	case KindCreateExtension:
		return "CREATE EXTENSION"
	case KindCreateSequence:
		return "CREATE SEQUENCE"
	default:
		return "other"
	}
}

// Statement proves the SQL it carries parsed as exactly one statement through
// the PostgreSQL grammar — the proof the executor requires before running
// anything (invariant ST-7). It can only be constructed by ParseOne and
// carries the facts the gate needs about that one statement.
type Statement struct {
	sql            string
	kind           Kind
	schema         string
	table          string
	concurrent     bool
	indexTarget    IndexTarget
	indexRelation  IndexRelation
	renamedTo      string
	enumType       TypeName
	enumValue      string
	enumNeighbor   string
	enumLabels     []string
	sequence       TableName
	sequenceParams SequenceParams
	sequenceReason string
	extension      ExtensionSpec
	cascades       bool
	buildsIndex    bool
	// finalizesDetach is true for an ALTER TABLE with a DETACH
	// PARTITION ... FINALIZE subcommand.
	finalizesDetach bool
	// commentsRemoved is true for a statement ParseOneRemovingComments
	// blanked comments out of.
	commentsRemoved bool
	// shown is the submitted text with each comment closed up to one space
	// when commentsRemoved, which Shown returns in place of the blanked
	// text.
	shown string
}

// IndexTarget identifies whether an index-maintenance statement's scope
// stays within one relation. IndexTargetOther means the scope is wider than
// one relation, for any reason — several indexes, a schema or database
// scope, or a cascading drop (see Cascades()) — so it is not a count of the
// relations the statement names. The gate uses this parse-only fact to keep
// forms requiring more than one lock acknowledgement out of
// accepted-blocking eligibility.
type IndexTarget int

const (
	// IndexTargetNone is carried by statements outside index maintenance.
	IndexTargetNone IndexTarget = iota
	// IndexTargetSingleRelation covers one DROP INDEX (without CASCADE),
	// REINDEX INDEX or TABLE, and ALTER INDEX ... RENAME TO.
	IndexTargetSingleRelation
	// IndexTargetOther covers the DROP and REINDEX scopes that do not stay
	// within one relation: several indexes in one DROP INDEX, DROP INDEX with
	// CASCADE (which also drops dependent objects), and REINDEX SCHEMA,
	// DATABASE, and SYSTEM.
	IndexTargetOther
)

// IndexTargets returns the closed set of index-maintenance target shapes.
func IndexTargets() []IndexTarget {
	return []IndexTarget{IndexTargetSingleRelation, IndexTargetOther}
}

// String returns the stable name of an index target shape.
func (t IndexTarget) String() string {
	switch t {
	case IndexTargetNone:
		return "none"
	case IndexTargetSingleRelation:
		return "single-relation"
	case IndexTargetOther:
		return "other"
	default:
		return fmt.Sprintf("IndexTarget(%d)", t)
	}
}

// IndexRelationKind says whether a single-relation index-maintenance
// statement names an index or a table.
type IndexRelationKind int

const (
	// IndexRelationNone is carried by statements that name no single
	// maintained relation.
	IndexRelationNone IndexRelationKind = iota
	// IndexRelationIndex means the statement names an index: DROP INDEX,
	// REINDEX INDEX, and ALTER INDEX ... RENAME TO.
	IndexRelationIndex
	// IndexRelationTable means the statement names a table: REINDEX TABLE.
	IndexRelationTable
)

// IndexRelation is the one relation a single-relation index-maintenance
// statement maintains, as the grammar spelled it. Schema is empty when the
// name was unqualified, so the session search_path resolves it. The
// acknowledgement of an accepted blocking statement resolves this name to
// the table whose lock the operator accepts; the parse boundary itself
// never consults a catalog.
type IndexRelation struct {
	Schema string
	Name   string
	Kind   IndexRelationKind
}

// SQL returns the original statement text as submitted.
func (s Statement) SQL() string { return s.sql }

// Kind returns the statement-type bucket.
func (s Statement) Kind() Kind { return s.kind }

// Schema returns the target table's schema qualification for ALTER TABLE,
// CREATE TABLE, and CREATE INDEX statements; empty when the statement was
// unqualified (search_path resolves it) or when the kind has no single
// table target.
func (s Statement) Schema() string { return s.schema }

// Table returns the target table name for ALTER TABLE, CREATE TABLE, and
// CREATE INDEX statements; empty for other kinds.
func (s Statement) Table() string { return s.table }

// Concurrent reports whether an index statement used its CONCURRENTLY form.
// It is always false for non-index kinds.
func (s Statement) Concurrent() bool { return s.concurrent }

// CommentsRemoved reports whether ParseOneRemovingComments removed comments
// from the submitted text, so SQL is not the text as submitted. It is false
// for every statement ParseOne returns.
func (s Statement) CommentsRemoved() bool { return s.commentsRemoved }

// Shown returns the statement as a report shows it: SQL, or for a statement
// whose comments were removed, the submitted text with each comment and the
// whitespace around it closed up to one space, since SQL then holds a run
// of spaces where each comment was. It is for showing, not running.
func (s Statement) Shown() string {
	if s.commentsRemoved {
		return s.shown
	}
	return s.sql
}

// IndexTarget returns the typed target shape of an index-maintenance statement.
func (s Statement) IndexTarget() IndexTarget { return s.indexTarget }

// IndexRelation returns the relation an IndexTargetSingleRelation statement
// names; the zero value for every other statement, including an
// IndexTargetOther statement that names one index but whose scope is wider,
// such as DROP INDEX ... CASCADE (see Cascades()).
func (s Statement) IndexRelation() IndexRelation { return s.indexRelation }

// RenamedTo returns the name an ALTER INDEX ... RENAME TO gives its index,
// as the grammar spelled it; empty for every other statement. The renamed
// index keeps its schema, so the name is never qualified.
func (s Statement) RenamedTo() string { return s.renamedTo }

// TypeName is a type a statement names: its schema as written, empty when
// the name is unqualified and resolves on the session search_path, and the
// type's own name.
type TypeName struct {
	Schema string
	Name   string
}

// EnumType returns the enum type an ALTER TYPE ... ADD VALUE adds a value
// to, or the one a CREATE TYPE ... AS ENUM creates; the zero value for every
// other statement.
func (s Statement) EnumType() TypeName { return s.enumType }

// AddedEnumValue returns the label an ALTER TYPE ... ADD VALUE adds, as the
// grammar spelled it; empty for every other statement.
func (s Statement) AddedEnumValue() string { return s.enumValue }

// EnumValueNeighbor returns the label an ALTER TYPE ... ADD VALUE places its
// value BEFORE or AFTER; empty when the statement names no position, and
// for every other statement. A position next to the empty label is not an
// enum value add, so a set position is never the empty label.
func (s Statement) EnumValueNeighbor() string { return s.enumNeighbor }

// CreatedEnumLabels returns the labels a CREATE TYPE ... AS ENUM declares,
// in declared order; nil for every other statement.
func (s Statement) CreatedEnumLabels() []string { return slices.Clone(s.enumLabels) }

// Cascades reports whether a DROP INDEX used CASCADE, which also drops the
// objects that depend on the index. It is always false for other statements.
func (s Statement) Cascades() bool { return s.cascades }

// BuildsIndex reports whether executing the statement creates a new index:
// every CREATE INDEX, and the ALTER TABLE shapes that build one as a side
// effect — ADD CONSTRAINT UNIQUE / PRIMARY KEY / EXCLUDE without USING
// INDEX, and ADD COLUMN with an inline UNIQUE or PRIMARY KEY. The server
// requires CREATE on the schema for these (the engine-role contract's index
// build tier), unlike in-place ALTERs — including USING INDEX adoption and
// rewrites that rebuild existing indexes, which are owner-gated only.
func (s Statement) BuildsIndex() bool { return s.buildsIndex }

// ErrNotOneStatement is returned by ParseOne when the input does not contain
// exactly one SQL statement.
var ErrNotOneStatement = errors.New("input must contain exactly one SQL statement")

// Canonical reprints one statement through the PostgreSQL deparser:
// grammar-canonical spelling, unnecessary quoting dropped. Commented input
// is refused (ErrCommentLoss): the parser drops comments, and reprinting
// must never silently discard content. It is the rendering the plan report
// carries, so both front doors describe the same change with the same
// string. Deparser output never feeds a model comparison or a schema
// fingerprint (see the package comment); the plan report's fingerprint is
// a plan identity, not a schema fingerprint.
func Canonical(sql string) (string, error) {
	if err := CheckNoComments(sql); err != nil {
		return "", err
	}
	node, err := parseSingle(sql)
	if err != nil {
		return "", err
	}
	return deparseOne(node)
}

// typeName reads a type name the grammar spelled as a list of name parts:
// the type alone, or its schema and the type. ok is false for any other
// shape, such as a name that also spells the database.
func typeName(parts []*pganalyze.Node) (TypeName, bool) {
	switch len(parts) {
	case 1:
		return TypeName{Name: parts[0].GetString_().GetSval()}, true
	case 2:
		return TypeName{Schema: parts[0].GetString_().GetSval(), Name: parts[1].GetString_().GetSval()}, true
	default:
		return TypeName{}, false
	}
}

// ParseOne parses sql with the PostgreSQL grammar and requires exactly one
// statement. A parse failure is surfaced to the caller, never guessed around.
func ParseOne(sql string) (Statement, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return Statement{}, fmt.Errorf("parse statement: %w", err)
	}
	if n := len(tree.GetStmts()); n != 1 {
		return Statement{}, fmt.Errorf("%w: got %d", ErrNotOneStatement, n)
	}
	st := Statement{sql: sql}
	node := tree.GetStmts()[0].GetStmt()
	switch {
	case node.GetInsertStmt() != nil, node.GetUpdateStmt() != nil, node.GetDeleteStmt() != nil, node.GetMergeStmt() != nil:
		st.kind = KindDataChange
	case node.GetGrantStmt() != nil, node.GetGrantRoleStmt() != nil, node.GetCreateRoleStmt() != nil,
		node.GetAlterRoleStmt() != nil, node.GetCreatePolicyStmt() != nil, node.GetAlterPolicyStmt() != nil,
		node.GetCreatePublicationStmt() != nil, node.GetAlterPublicationStmt() != nil,
		node.GetCreateSubscriptionStmt() != nil, node.GetAlterSubscriptionStmt() != nil:
		st.kind = KindProvisioning
	case node.GetAlterTableStmt() != nil:
		alter := node.GetAlterTableStmt()
		// ALTER INDEX (and ALTER VIEW etc.) also parse as AlterTableStmt;
		// only a true table target is KindAlterTable.
		if alter.GetObjtype() != pganalyze.ObjectType_OBJECT_TABLE {
			return st, nil
		}
		st.kind = KindAlterTable
		st.schema = alter.GetRelation().GetSchemaname()
		st.table = alter.GetRelation().GetRelname()
		st.buildsIndex = alterBuildsIndex(alter)
		st.finalizesDetach = alterFinalizesDetach(alter)
	case node.GetCreateStmt() != nil:
		rel := node.GetCreateStmt().GetRelation()
		st.kind = KindCreateTable
		st.schema = rel.GetSchemaname()
		st.table = rel.GetRelname()
	case node.GetRenameStmt() != nil:
		// ALTER TABLE ... RENAME TO / RENAME COLUMN / RENAME CONSTRAINT
		// parse as RenameStmt, not AlterTableStmt. Only table-targeted
		// renames are KindAlterTable: RENAME TO carries OBJECT_TABLE as the
		// rename type, RENAME COLUMN carries it as the relation type, and
		// RENAME CONSTRAINT carries the table-specific OBJECT_TABCONSTRAINT.
		// ALTER INDEX ... RENAME TO carries OBJECT_INDEX and is
		// KindRenameIndex; ALTER VIEW and the other relation renames carry
		// their own object types and stay KindOther.
		ren := node.GetRenameStmt()
		if ren.GetRenameType() == pganalyze.ObjectType_OBJECT_INDEX {
			st.kind = KindRenameIndex
			st.indexTarget = IndexTargetSingleRelation
			st.indexRelation = reindexedRelation(ren.GetRelation(), IndexRelationIndex)
			st.renamedTo = ren.GetNewname()
			return st, nil
		}
		if ren.GetRenameType() != pganalyze.ObjectType_OBJECT_TABLE &&
			ren.GetRenameType() != pganalyze.ObjectType_OBJECT_TABCONSTRAINT &&
			ren.GetRelationType() != pganalyze.ObjectType_OBJECT_TABLE {
			return st, nil
		}
		st.kind = KindAlterTable
		st.schema = ren.GetRelation().GetSchemaname()
		st.table = ren.GetRelation().GetRelname()
	case node.GetAlterEnumStmt() != nil:
		// ALTER TYPE ... ADD VALUE and ALTER TYPE ... RENAME VALUE both
		// parse as AlterEnumStmt; only the form that adds a value, named
		// by at most a schema and a type, is KindAddEnumValue. RENAME
		// VALUE stays KindOther, as does a name that also spells the
		// database.
		enum := node.GetAlterEnumStmt()
		adds, err := addsEnumValue(sql, enum)
		if err != nil {
			return Statement{}, err
		}
		if !adds {
			return st, nil
		}
		name, ok := typeName(enum.GetTypeName())
		if !ok {
			return st, nil
		}
		st.kind = KindAddEnumValue
		st.enumType = name
		st.enumValue = enum.GetNewVal()
		st.enumNeighbor = enum.GetNewValNeighbor()
	case node.GetCreateEnumStmt() != nil:
		// A CREATE TYPE ... AS ENUM named by at most a schema and a type is
		// KindCreateEnumType. A name that also spells the database stays
		// catalog work, which the gate refuses as direct operator work.
		create := node.GetCreateEnumStmt()
		name, ok := typeName(create.GetTypeName())
		if !ok {
			st.kind = KindCatalogWork
			return st, nil
		}
		labels, err := enumLabels(create)
		if err != nil {
			return Statement{}, err
		}
		st.kind = KindCreateEnumType
		st.enumType = name
		st.enumLabels = labels
	case node.GetCreateExtensionStmt() != nil:
		// A plain CREATE EXTENSION is KindCreateExtension. CASCADE stays
		// catalog work, which the gate refuses as direct operator work, and
		// so does IF NOT EXISTS: imperatively it reports success over an
		// extension of any schema and version, so the engine could confirm
		// nothing it created. A desired extension file takes IF NOT EXISTS
		// through its own door.
		spec, ifNotExists, err := createdExtension(node.GetCreateExtensionStmt())
		if err != nil {
			st.kind = KindCatalogWork
			return st, nil
		}
		if ifNotExists {
			st.kind = KindCatalogWork
			return st, nil
		}
		st.kind = KindCreateExtension
		st.extension = spec
	case node.GetCreateSeqStmt() != nil:
		// A plain CREATE SEQUENCE is KindCreateSequence. One the engine does
		// not run as a plain create, such as OWNED BY or IF NOT EXISTS,
		// stays catalog work, which the gate refuses as direct operator
		// work.
		name, params, err := createdSequence(node.GetCreateSeqStmt())
		if err != nil {
			st.kind = KindCatalogWork
			st.sequenceReason = err.Error()
			return st, nil
		}
		st.kind = KindCreateSequence
		st.sequence = name
		st.sequenceParams = params
	case node.GetAlterObjectSchemaStmt() != nil:
		// ALTER TABLE ... SET SCHEMA parses as AlterObjectSchemaStmt; only
		// the table-targeted form is KindAlterTable.
		move := node.GetAlterObjectSchemaStmt()
		if move.GetObjectType() != pganalyze.ObjectType_OBJECT_TABLE {
			return st, nil
		}
		st.kind = KindAlterTable
		st.schema = move.GetRelation().GetSchemaname()
		st.table = move.GetRelation().GetRelname()
	case node.GetIndexStmt() != nil:
		rel := node.GetIndexStmt().GetRelation()
		st.kind = KindCreateIndex
		st.schema = rel.GetSchemaname()
		st.table = rel.GetRelname()
		st.concurrent = node.GetIndexStmt().GetConcurrent()
		st.buildsIndex = true
	case node.GetDropStmt() != nil:
		if node.GetDropStmt().GetRemoveType() == pganalyze.ObjectType_OBJECT_INDEX {
			st.kind = KindDropIndex
			st.concurrent = node.GetDropStmt().GetConcurrent()
			st.cascades = node.GetDropStmt().GetBehavior() == pganalyze.DropBehavior_DROP_CASCADE
			objects := node.GetDropStmt().GetObjects()
			// CASCADE also drops the objects that depend on the named index,
			// so its scope is wider than the one relation it names.
			if len(objects) == 1 && !st.cascades {
				st.indexTarget = IndexTargetSingleRelation
				st.indexRelation = droppedIndex(objects[0])
			} else {
				st.indexTarget = IndexTargetOther
			}
		} else {
			st.kind = KindCatalogWork
		}
	case node.GetReindexStmt() != nil:
		reindex := node.GetReindexStmt()
		st.kind = KindReindex
		st.concurrent = reindexConcurrently(reindex)
		switch reindex.GetKind() {
		case pganalyze.ReindexObjectType_REINDEX_OBJECT_INDEX:
			st.indexTarget = IndexTargetSingleRelation
			st.indexRelation = reindexedRelation(reindex.GetRelation(), IndexRelationIndex)
		case pganalyze.ReindexObjectType_REINDEX_OBJECT_TABLE:
			st.indexTarget = IndexTargetSingleRelation
			st.indexRelation = reindexedRelation(reindex.GetRelation(), IndexRelationTable)
		default:
			st.indexTarget = IndexTargetOther
		}
	default:
		// Parsed statements that are recognized catalog operations are direct
		// operator work. Truly unknown grammar nodes retain KindOther.
		// Creating a type (enum, domain, composite, or range) is bootstrap
		// catalog work: no table holds it yet, so there is no concurrent
		// access for an engine to protect.
		if node.GetViewStmt() != nil || node.GetCreateFunctionStmt() != nil || node.GetCreateTrigStmt() != nil ||
			node.GetCreateExtensionStmt() != nil || node.GetCommentStmt() != nil ||
			node.GetCreateEnumStmt() != nil || node.GetCreateDomainStmt() != nil || node.GetCompositeTypeStmt() != nil ||
			node.GetCreateRangeStmt() != nil {
			st.kind = KindCatalogWork
		}
	}
	return st, nil
}

// alterBuildsIndex reports whether any of the ALTER TABLE's operations
// creates a new index as a side effect: ADD CONSTRAINT UNIQUE / PRIMARY
// KEY / EXCLUDE builds the constraint's backing index unless it adopts an
// existing one with USING INDEX, and ADD COLUMN builds one for an inline
// UNIQUE or PRIMARY KEY column constraint.
func alterBuildsIndex(alter *pganalyze.AlterTableStmt) bool {
	for _, node := range alter.GetCmds() {
		cmd := node.GetAlterTableCmd()
		switch cmd.GetSubtype() {
		case pganalyze.AlterTableType_AT_AddConstraint:
			if constraintBuildsIndex(cmd.GetDef().GetConstraint()) {
				return true
			}
		case pganalyze.AlterTableType_AT_AddColumn:
			for _, c := range cmd.GetDef().GetColumnDef().GetConstraints() {
				if constraintBuildsIndex(c.GetConstraint()) {
					return true
				}
			}
		}
	}
	return false
}

// constraintBuildsIndex reports whether the constraint builds a new backing
// index. USING INDEX adoption carries the existing index's name and builds
// nothing.
func constraintBuildsIndex(con *pganalyze.Constraint) bool {
	if con == nil || con.GetIndexname() != "" {
		return false
	}
	switch con.GetContype() {
	case pganalyze.ConstrType_CONSTR_UNIQUE,
		pganalyze.ConstrType_CONSTR_PRIMARY,
		pganalyze.ConstrType_CONSTR_EXCLUSION:
		return true
	default:
		return false
	}
}

// droppedIndex names the one index a DROP INDEX drops. The grammar spells
// the object as a name list whose last item is the index and whose optional
// preceding item is its schema.
func droppedIndex(object *pganalyze.Node) IndexRelation {
	items := object.GetList().GetItems()
	rel := IndexRelation{Kind: IndexRelationIndex}
	if len(items) == 0 {
		return rel
	}
	rel.Name = items[len(items)-1].GetString_().GetSval()
	if len(items) > 1 {
		rel.Schema = items[len(items)-2].GetString_().GetSval()
	}
	return rel
}

// reindexedRelation names the index or table a REINDEX INDEX or REINDEX
// TABLE rebuilds, or the index an ALTER INDEX ... RENAME TO renames.
func reindexedRelation(rel *pganalyze.RangeVar, kind IndexRelationKind) IndexRelation {
	return IndexRelation{Schema: rel.GetSchemaname(), Name: rel.GetRelname(), Kind: kind}
}

// reindexConcurrently reports whether a REINDEX statement runs
// concurrently. The grammar carries CONCURRENTLY as a generic option, and
// the server reads a value given with it as a boolean: CONCURRENTLY,
// CONCURRENTLY true, and CONCURRENTLY 1 rebuild concurrently, while
// CONCURRENTLY false and CONCURRENTLY 0 rebuild with the blocking lock. The
// last occurrence decides, though the server refuses a repeated option.
func reindexConcurrently(stmt *pganalyze.ReindexStmt) bool {
	concurrent := false
	for _, p := range stmt.GetParams() {
		if isConcurrentlyOption(p) {
			concurrent = optionEnabled(p.GetDefElem().GetArg())
		}
	}
	return concurrent
}

// isConcurrentlyOption reports whether a REINDEX parameter is the
// CONCURRENTLY option.
func isConcurrentlyOption(p *pganalyze.Node) bool {
	return strings.EqualFold(p.GetDefElem().GetDefname(), "concurrently")
}

// optionEnabled reads a boolean option's value as the server's
// defGetBoolean does: no value, a nonzero integer, or true or on in any
// case enable it; zero, false, and off disable it. Any other value the
// server rejects outright, and it reads as enabled here, the reading that
// flags and refuses more.
func optionEnabled(arg *pganalyze.Node) bool {
	switch {
	case arg == nil:
		return true
	case arg.GetInteger() != nil:
		return arg.GetInteger().GetIval() != 0
	case arg.GetString_() != nil:
		switch strings.ToLower(arg.GetString_().GetSval()) {
		case "false", "off":
			return false
		}
	}
	return true
}
