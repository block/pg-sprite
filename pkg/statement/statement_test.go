package statement

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOneKinds(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want Statement
	}{
		{
			name: "alter table unqualified",
			sql:  "ALTER TABLE users ADD COLUMN age int",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter table schema-qualified",
			sql:  "ALTER TABLE billing.invoices DROP COLUMN note",
			want: Statement{kind: KindAlterTable, schema: "billing", table: "invoices"},
		},
		{
			name: "alter table quoted mixed-case identifier",
			sql:  `ALTER TABLE "Order Items" ADD COLUMN qty int`,
			want: Statement{kind: KindAlterTable, table: "Order Items"},
		},
		{
			name: "alter table if exists",
			sql:  "ALTER TABLE IF EXISTS users ADD COLUMN age int",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter table rename to parses as RenameStmt but is a table target",
			sql:  "ALTER TABLE users RENAME TO users_old",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter table rename column",
			sql:  "ALTER TABLE users RENAME COLUMN a TO b",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter table rename constraint",
			sql:  "ALTER TABLE users RENAME CONSTRAINT users_pk TO users_pkey",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter table rename schema-qualified",
			sql:  "ALTER TABLE billing.users RENAME COLUMN a TO b",
			want: Statement{kind: KindAlterTable, schema: "billing", table: "users"},
		},
		{
			name: "alter table set schema parses as AlterObjectSchemaStmt but is a table target",
			sql:  "ALTER TABLE users SET SCHEMA archive",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter table owner to",
			sql:  "ALTER TABLE users OWNER TO app_owner",
			want: Statement{kind: KindAlterTable, table: "users"},
		},
		{
			name: "alter view rename is not a table target",
			sql:  "ALTER VIEW v RENAME TO w",
			want: Statement{kind: KindOther},
		},
		{
			// An index rename names an index, not a table: no table
			// target, and the index it renames as the one relation.
			name: "alter index rename names the index, not a table",
			sql:  "ALTER INDEX i RENAME TO j",
			want: Statement{kind: KindRenameIndex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Name: "i", Kind: IndexRelationIndex}, renamedTo: "j"},
		},
		{
			name: "alter index rename schema-qualified keeps the index's schema",
			sql:  "ALTER INDEX app.users_email_idx RENAME TO users_email_key",
			want: Statement{kind: KindRenameIndex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Schema: "app", Name: "users_email_idx", Kind: IndexRelationIndex}, renamedTo: "users_email_key"},
		},
		{
			// An enum value add names a type, not a table: no table
			// target, and the type and the label it adds.
			name: "alter type add value names the type, not a table",
			sql:  "ALTER TYPE mood ADD VALUE 'calm' AFTER 'happy'",
			want: Statement{kind: KindAddEnumValue, enumType: TypeName{Name: "mood"}, enumValue: "calm", enumNeighbor: "happy"},
		},
		{
			name: "alter type add value before a label keeps the label it is placed next to",
			sql:  "ALTER TYPE app.mood ADD VALUE 'calm' BEFORE 'sad'",
			want: Statement{kind: KindAddEnumValue, enumType: TypeName{Schema: "app", Name: "mood"}, enumValue: "calm", enumNeighbor: "sad"},
		},
		{
			name: "alter type add value schema-qualified keeps the type's schema",
			sql:  "ALTER TYPE app.mood ADD VALUE IF NOT EXISTS 'calm'",
			want: Statement{kind: KindAddEnumValue, enumType: TypeName{Schema: "app", Name: "mood"}, enumValue: "calm"},
		},
		{
			name: "alter type rename value is not an enum value add",
			sql:  "ALTER TYPE mood RENAME VALUE 'sad' TO 'blue'",
			want: Statement{kind: KindOther},
		},
		{
			// The parse tree spells an empty old label as no old label,
			// so the form is told apart by its keywords.
			name: "alter type renaming the empty label is not an enum value add",
			sql:  "ALTER TYPE mood RENAME VALUE '' TO 'blue'",
			want: Statement{kind: KindOther},
		},
		{
			name: "alter type renaming the empty label of a type named add is not an enum value add",
			sql:  `ALTER TYPE "add" RENAME VALUE '' TO 'blue'`,
			want: Statement{kind: KindOther},
		},
		{
			// The tree spells BEFORE '' as no position, so no rendering
			// would carry where the value goes.
			name: "alter type add value next to the empty label is not admitted",
			sql:  "ALTER TYPE mood ADD VALUE 'calm' BEFORE ''",
			want: Statement{kind: KindOther},
		},
		{
			name: "alter type adding the empty label is an enum value add",
			sql:  "ALTER TYPE mood ADD VALUE ''",
			want: Statement{kind: KindAddEnumValue, enumType: TypeName{Name: "mood"}, enumValue: ""},
		},
		{
			name: "alter type add value on a type named rename is an enum value add",
			sql:  "ALTER TYPE app.rename /* the type */ ADD VALUE 'calm'",
			want: Statement{kind: KindAddEnumValue, enumType: TypeName{Schema: "app", Name: "rename"}, enumValue: "calm"},
		},
		{
			name: "alter type add value naming the database is not an enum value add",
			sql:  "ALTER TYPE db.app.mood ADD VALUE 'calm'",
			want: Statement{kind: KindOther},
		},
		{
			name: "alter sequence set schema is not a table target",
			sql:  "ALTER SEQUENCE s SET SCHEMA archive",
			want: Statement{kind: KindOther},
		},
		{
			name: "create index",
			sql:  "CREATE INDEX idx_users_email ON users (email)",
			want: Statement{kind: KindCreateIndex, table: "users", buildsIndex: true},
		},
		{
			name: "create index schema-qualified",
			sql:  "CREATE INDEX idx_users_email ON billing.users (email)",
			want: Statement{kind: KindCreateIndex, schema: "billing", table: "users", buildsIndex: true},
		},
		{
			name: "create unique index concurrently is a concurrent index statement",
			sql:  "CREATE UNIQUE INDEX CONCURRENTLY idx ON users (email)",
			want: Statement{kind: KindCreateIndex, table: "users", concurrent: true, buildsIndex: true},
		},
		{
			name: "drop index",
			sql:  "DROP INDEX idx_users_email",
			want: Statement{kind: KindDropIndex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Name: "idx_users_email", Kind: IndexRelationIndex}},
		},
		{
			name: "drop schema-qualified index names the index's schema",
			sql:  "DROP INDEX app.idx_users_email",
			want: Statement{kind: KindDropIndex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Schema: "app", Name: "idx_users_email", Kind: IndexRelationIndex}},
		},
		{
			name: "drop of several indexes names no single relation",
			sql:  "DROP INDEX idx_a, idx_b",
			want: Statement{kind: KindDropIndex, indexTarget: IndexTargetOther},
		},
		{
			name: "drop index restrict is the default behavior spelled out",
			sql:  "DROP INDEX app.idx_users_email RESTRICT",
			want: Statement{kind: KindDropIndex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Schema: "app", Name: "idx_users_email", Kind: IndexRelationIndex}},
		},
		{
			// CASCADE also drops the objects that depend on the index, such as a
			// foreign key on another table, so the statement's scope is not the
			// one relation it names.
			name: "drop index cascade names no single relation",
			sql:  "DROP INDEX app.idx_users_email CASCADE",
			want: Statement{kind: KindDropIndex, indexTarget: IndexTargetOther, cascades: true},
		},
		{
			name: "drop index concurrently",
			sql:  "DROP INDEX CONCURRENTLY idx_users_email",
			want: Statement{kind: KindDropIndex, concurrent: true, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Name: "idx_users_email", Kind: IndexRelationIndex}},
		},
		{
			name: "reindex table",
			sql:  "REINDEX TABLE users",
			want: Statement{kind: KindReindex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Name: "users", Kind: IndexRelationTable}},
		},
		{
			name: "reindex index",
			sql:  "REINDEX INDEX idx_users_email",
			want: Statement{kind: KindReindex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Name: "idx_users_email", Kind: IndexRelationIndex}},
		},
		{
			name: "reindex schema-qualified index names the index's schema",
			sql:  "REINDEX INDEX app.idx_users_email",
			want: Statement{kind: KindReindex, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Schema: "app", Name: "idx_users_email", Kind: IndexRelationIndex}},
		},
		{
			name: "reindex schema names no single relation",
			sql:  "REINDEX SCHEMA app",
			want: Statement{kind: KindReindex, indexTarget: IndexTargetOther},
		},
		{
			name: "reindex table concurrently",
			sql:  "REINDEX TABLE CONCURRENTLY users",
			want: Statement{kind: KindReindex, concurrent: true, indexTarget: IndexTargetSingleRelation,
				indexRelation: IndexRelation{Name: "users", Kind: IndexRelationTable}},
		},
		{
			name: "alter index parses as AlterTableStmt but is not a table target",
			sql:  "ALTER INDEX idx_users_email SET (fillfactor = 90)",
			want: Statement{kind: KindOther},
		},
		{
			name: "drop table is not a drop-index",
			sql:  "DROP TABLE users",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create table",
			sql:  "CREATE TABLE t (id int)",
			want: Statement{kind: KindCreateTable, table: "t"},
		},
		{
			name: "dml",
			sql:  "UPDATE users SET age = 1",
			want: Statement{kind: KindDataChange},
		},
		{
			name: "grant is provisioning, unlike create role catalog syntax",
			sql:  "GRANT SELECT ON users TO app",
			want: Statement{kind: KindProvisioning},
		},
		{
			name: "insert is data change, unlike create table as",
			sql:  "INSERT INTO users VALUES (1)",
			want: Statement{kind: KindDataChange},
		},
		{
			name: "create table as is neither a plain create table nor a data change",
			sql:  "CREATE TABLE users_copy AS SELECT * FROM users",
			want: Statement{kind: KindOther},
		},
		{
			name: "delete is data change",
			sql:  "DELETE FROM users WHERE id = 1",
			want: Statement{kind: KindDataChange},
		},
		{
			name: "merge is data change",
			sql:  "MERGE INTO users u USING staged s ON u.id = s.id WHEN MATCHED THEN UPDATE SET age = s.age",
			want: Statement{kind: KindDataChange},
		},
		{
			name: "create role is provisioning",
			sql:  "CREATE ROLE app LOGIN",
			want: Statement{kind: KindProvisioning},
		},
		{
			name: "row-level-security policy is provisioning",
			sql:  "CREATE POLICY p ON users USING (owner = current_user)",
			want: Statement{kind: KindProvisioning},
		},
		{
			name: "publication is provisioning",
			sql:  "CREATE PUBLICATION pub FOR TABLE users",
			want: Statement{kind: KindProvisioning},
		},
		{
			name: "create view is catalog work",
			sql:  "CREATE VIEW v AS SELECT id FROM users",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create function is catalog work",
			sql:  "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create trigger is catalog work",
			sql:  "CREATE TRIGGER trg BEFORE INSERT ON users FOR EACH ROW EXECUTE FUNCTION f()",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create extension",
			sql:  "CREATE EXTENSION pg_stat_statements",
			want: Statement{kind: KindCreateExtension, extension: ExtensionSpec{Name: "pg_stat_statements"}},
		},
		{
			name: "create extension with schema and version",
			sql:  "CREATE EXTENSION pgcrypto SCHEMA extensions VERSION '1.3'",
			want: Statement{kind: KindCreateExtension, extension: ExtensionSpec{Name: "pgcrypto", Schema: "extensions", Version: "1.3"}},
		},
		{
			name: "create extension if not exists is catalog work",
			sql:  "CREATE EXTENSION IF NOT EXISTS pgcrypto",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create extension cascade is catalog work",
			sql:  "CREATE EXTENSION earthdistance CASCADE",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create sequence",
			sql:  "CREATE SEQUENCE users_id_seq",
			want: Statement{kind: KindCreateSequence, sequence: TableName{Name: "users_id_seq"}, sequenceParams: SequenceParams{
				DataType: "bigint", Start: 1, Min: 1, Max: math.MaxInt64, Increment: 1, Cache: 1,
			}},
		},
		{
			name: "create sequence owned by a column is catalog work",
			sql:  "CREATE SEQUENCE users_id_seq OWNED BY users.id",
			want: Statement{kind: KindCatalogWork, sequenceReason: "unsupported sequence option: OWNED BY"},
		},
		{
			name: "create enum type",
			sql:  "CREATE TYPE mood AS ENUM ('happy', 'sad')",
			want: Statement{kind: KindCreateEnumType, enumType: TypeName{Name: "mood"}, enumLabels: []string{"happy", "sad"}},
		},
		{
			name: "create enum type qualified",
			sql:  "CREATE TYPE app.mood AS ENUM ()",
			want: Statement{kind: KindCreateEnumType, enumType: TypeName{Schema: "app", Name: "mood"}, enumLabels: []string{}},
		},
		{
			name: "create domain is catalog work",
			sql:  "CREATE DOMAIN positive AS int CHECK (VALUE > 0)",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create composite type is catalog work",
			sql:  "CREATE TYPE address AS (zip text)",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "create range type is catalog work",
			sql:  "CREATE TYPE span AS RANGE (subtype = int4)",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "comment is catalog work",
			sql:  "COMMENT ON TABLE users IS 'people'",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "drop view is catalog work, unlike drop index",
			sql:  "DROP VIEW v",
			want: Statement{kind: KindCatalogWork},
		},
		{
			name: "vacuum is unnamed grammar and stays other",
			sql:  "VACUUM users",
			want: Statement{kind: KindOther},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseOne(tt.sql)
			require.NoError(t, err)
			tt.want.sql = tt.sql
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseOneRejectsInvalidSQL(t *testing.T) {
	_, err := ParseOne("ALTER TABEL users ADD COLUMN age int")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parse statement")
}

func TestParseOneRejectsMultipleStatements(t *testing.T) {
	_, err := ParseOne("ALTER TABLE a ADD COLUMN x int; ALTER TABLE b ADD COLUMN y int")
	require.ErrorIs(t, err, ErrNotOneStatement)
}

// A second statement smuggled behind a legitimate ALTER never yields a
// Statement at all — the executor only accepts what ParseOne constructs, so
// multi-statement SQL is unrepresentable downstream (invariant ST-7).
func TestParseOneRejectsSmuggledStatement(t *testing.T) {
	_, err := ParseOne("ALTER TABLE t ADD COLUMN a int; DROP TABLE victim")
	require.ErrorIs(t, err, ErrNotOneStatement)
}

func TestParseOneRejectsEmptyInput(t *testing.T) {
	_, err := ParseOne("")
	require.ErrorIs(t, err, ErrNotOneStatement)
}

func TestKindString(t *testing.T) {
	assert.Equal(t, "ALTER TABLE", KindAlterTable.String())
	assert.Equal(t, "CREATE INDEX", KindCreateIndex.String())
	assert.Equal(t, "DROP INDEX", KindDropIndex.String())
	assert.Equal(t, "REINDEX", KindReindex.String())
	assert.Equal(t, "other", KindOther.String())
}

// Canonical is the report's one rendering per change: the diff door's
// quoted generation and the alter door's hand-written text converge on the
// same string, so a consumer hashing or displaying report SQL sees one
// spelling regardless of front door.
func TestCanonicalConvergesQuotingAcrossFrontDoors(t *testing.T) {
	generated, err := Canonical(`ALTER TABLE "t_1"."t" DROP COLUMN "doomed"`)
	require.NoError(t, err)
	submitted, err := Canonical("ALTER TABLE t_1.t DROP COLUMN doomed")
	require.NoError(t, err)
	assert.Equal(t, generated, submitted)

	// Identifiers that need quoting keep it.
	kept, err := Canonical(`ALTER TABLE "Mixed Case" DROP COLUMN c`)
	require.NoError(t, err)
	assert.Contains(t, kept, `"Mixed Case"`)
}

func TestCanonicalRefusesNotExactlyOneStatement(t *testing.T) {
	_, err := Canonical("ALTER TABLE t DROP COLUMN a; ALTER TABLE t DROP COLUMN b")
	require.ErrorIs(t, err, ErrNotOneStatement)
	_, err = Canonical("not sql")
	require.Error(t, err)
}

// Reprinting through the deparser drops comments, so Canonical refuses
// commented input rather than silently discarding content.
func TestCanonicalRefusesCommentedInput(t *testing.T) {
	_, err := Canonical("ALTER TABLE t DROP COLUMN a -- doomed")
	require.ErrorIs(t, err, ErrCommentLoss)
	_, err = Canonical("ALTER TABLE t /* keep */ DROP COLUMN a")
	require.ErrorIs(t, err, ErrCommentLoss)
}

func TestBuildsIndex(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{"create index", "CREATE INDEX i ON s.t (c)", true},
		{"create index concurrently", "CREATE INDEX CONCURRENTLY i ON s.t (c)", true},
		{"add unique constraint", "ALTER TABLE s.t ADD CONSTRAINT u UNIQUE (c)", true},
		{"add primary key", "ALTER TABLE s.t ADD CONSTRAINT p PRIMARY KEY (c)", true},
		{"add exclusion constraint", "ALTER TABLE s.t ADD CONSTRAINT x EXCLUDE USING gist (c WITH =)", true},
		{"add column with inline unique", "ALTER TABLE s.t ADD COLUMN e int UNIQUE", true},
		{"add column with inline primary key", "ALTER TABLE s.t ADD COLUMN e int PRIMARY KEY", true},
		{"unique using index adopts an existing index", "ALTER TABLE s.t ADD CONSTRAINT u UNIQUE USING INDEX u", false},
		{"primary key using index adopts an existing index", "ALTER TABLE s.t ADD CONSTRAINT p PRIMARY KEY USING INDEX p", false},
		{"plain add column", "ALTER TABLE s.t ADD COLUMN e int", false},
		{"check constraint builds nothing", "ALTER TABLE s.t ADD CONSTRAINT c CHECK (e > 0)", false},
		{"foreign key builds nothing on the referencing table", "ALTER TABLE s.t ADD CONSTRAINT fk FOREIGN KEY (e) REFERENCES s.p (id)", false},
		{"rewriting type change rebuilds existing indexes only", "ALTER TABLE s.t ALTER COLUMN c TYPE bigint", false},
		{"set not null", "ALTER TABLE s.t ALTER COLUMN c SET NOT NULL", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := ParseOne(tt.sql)
			require.NoError(t, err)
			assert.Equal(t, tt.want, st.BuildsIndex())
		})
	}
}

// The closed set is complete: Kinds() enumerates exactly the Kind constants
// the iota block in statement.go declares, and every named kind has its own
// String(). A length check pinned to the last constant would keep passing
// after a kind is appended past it and left out of the walk.
func TestKindsIsClosedAndNamed(t *testing.T) {
	kinds := Kinds()
	require.Equal(t, KindOther, kinds[0], "the catch-all leads the walk")

	declared := declaredKinds(t)
	enumerated := make(map[Kind]struct{}, len(kinds))
	names := map[string]bool{}
	for _, k := range kinds {
		_, dup := enumerated[k]
		assert.False(t, dup, "duplicate kind %d", k)
		enumerated[k] = struct{}{}
		assert.NotEmpty(t, k.String())
		assert.False(t, names[k.String()], "duplicate kind name %q", k.String())
		names[k.String()] = true
		if k != KindOther {
			assert.NotEqual(t, KindOther.String(), k.String(),
				"kind %d falls through to the catch-all name", k)
		}
	}
	assert.Equal(t, declared, enumerated,
		"Kinds() must enumerate exactly the Kind constants statement.go declares")
}

// The closed set is complete: OpKinds() enumerates exactly the OpKind
// constants the iota block in ops.go declares, and every shape other than
// OpUnrecognized has its own Describe() label rather than the catch-all.
func TestOpKindsIsClosedAndDescribed(t *testing.T) {
	kinds := OpKinds()
	require.Equal(t, OpUnrecognized, kinds[0], "the catch-all leads the walk")

	declared := map[OpKind]struct{}{}
	for v := range declaredIotaValues(t, "ops.go", "OpUnrecognized") {
		declared[OpKind(v)] = struct{}{}
	}
	enumerated := make(map[OpKind]struct{}, len(kinds))
	unrecognized := Op{Kind: OpUnrecognized}.Describe()
	for _, k := range kinds {
		_, dup := enumerated[k]
		assert.False(t, dup, "duplicate op kind %d", k)
		enumerated[k] = struct{}{}
		if k != OpUnrecognized {
			assert.NotEqual(t, unrecognized, Op{Kind: k}.Describe(),
				"op kind %d falls through to the catch-all label", k)
		}
	}
	assert.Equal(t, declared, enumerated,
		"OpKinds() must enumerate exactly the OpKind constants ops.go declares")
}

// IndexTargets() is the closed set the eligibility registry walks, so it
// must name every declared target shape except IndexTargetNone, which
// marks statements outside index maintenance rather than a shape of one.
// Each named shape has its own String() rather than the numeric fallback.
func TestIndexTargetsIsClosedAndNamed(t *testing.T) {
	targets := IndexTargets()
	assert.NotContains(t, targets, IndexTargetNone, "the non-shape is not a target the registry decides")

	declared := declaredIotaValues(t, "statement.go", "IndexTargetNone")
	delete(declared, int(IndexTargetNone))
	enumerated := make(map[int]struct{}, len(targets))
	names := map[string]bool{}
	for _, target := range targets {
		_, dup := enumerated[int(target)]
		assert.False(t, dup, "duplicate index target %d", target)
		enumerated[int(target)] = struct{}{}
		assert.NotContains(t, target.String(), "IndexTarget(", "target %d falls through to the numeric name", target)
		assert.False(t, names[target.String()], "duplicate index target name %q", target.String())
		names[target.String()] = true
	}
	assert.Equal(t, declared, enumerated,
		"IndexTargets() must enumerate exactly the IndexTarget constants statement.go declares after IndexTargetNone")
	assert.Equal(t, "none", IndexTargetNone.String())
}

// declaredKinds parses statement.go and returns the value of every constant
// in the iota block that KindOther opens.
func declaredKinds(t *testing.T) map[Kind]struct{} {
	t.Helper()
	values := declaredIotaValues(t, "statement.go", "KindOther")
	declared := make(map[Kind]struct{}, len(values))
	for v := range values {
		declared[Kind(v)] = struct{}{}
	}
	return declared
}

// declaredIotaValues parses file and returns the value of every
// constant in the iota block that the named anchor constant opens.
func declaredIotaValues(t *testing.T, file, anchor string) map[int]struct{} {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	require.NoError(t, err)

	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST || len(gen.Specs) == 0 {
			continue
		}
		first, ok := gen.Specs[0].(*ast.ValueSpec)
		if !ok || len(first.Names) != 1 || first.Names[0].Name != anchor {
			continue
		}
		declared := make(map[int]struct{}, len(gen.Specs))
		for i, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			require.True(t, ok)
			require.Len(t, vs.Names, 1, "one constant per line in the %s iota block", anchor)
			if i == 0 {
				require.Len(t, vs.Values, 1, "%s opens the iota block", anchor)
				ident, ok := vs.Values[0].(*ast.Ident)
				require.True(t, ok && ident.Name == "iota", "%s is the iota anchor", anchor)
			} else {
				require.Empty(t, vs.Values, "%s takes its value from iota", vs.Names[0].Name)
			}
			declared[i] = struct{}{}
		}
		return declared
	}
	t.Fatalf("%s declares no const block opened by %s", file, anchor)
	return nil
}
