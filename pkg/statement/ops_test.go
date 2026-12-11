package statement_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/statement"
)

func parseOneOp(t *testing.T, sql string) statement.Op {
	t.Helper()
	ops, err := statement.ParseOps(sql)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	return ops[0]
}

func TestParseOpsShapes(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want statement.Op
	}{
		{
			name: "add column plain",
			sql:  "ALTER TABLE t ADD COLUMN age int",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "age", NewType: "int4"},
		},
		{
			name: "add column if not exists",
			sql:  "ALTER TABLE t ADD COLUMN IF NOT EXISTS age int",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "age", NewType: "int4", IfNotExists: true},
		},
		{
			name: "add column constant default",
			sql:  "ALTER TABLE t ADD COLUMN age int DEFAULT 0",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "age", NewType: "int4", Default: statement.DefaultConstant},
		},
		{
			name: "add column cast constant default",
			sql:  "ALTER TABLE t ADD COLUMN created timestamptz DEFAULT '2020-01-01'::timestamptz",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "created", NewType: "timestamptz", Default: statement.DefaultConstant},
		},
		{
			name: "add column function default",
			sql:  "ALTER TABLE t ADD COLUMN id uuid DEFAULT uuid_generate_v4()",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "id", NewType: "uuid", Default: statement.DefaultExpression},
		},
		{
			name: "add column value function default",
			sql:  "ALTER TABLE t ADD COLUMN created timestamptz DEFAULT CURRENT_TIMESTAMP",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "created", NewType: "timestamptz", Default: statement.DefaultExpression},
		},
		{
			name: "add column serial",
			sql:  "ALTER TABLE t ADD COLUMN n serial",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "n", NewType: "serial", Default: statement.DefaultExpression},
		},
		{
			name: "add column identity",
			sql:  "ALTER TABLE t ADD COLUMN n bigint GENERATED ALWAYS AS IDENTITY",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "n", NewType: "int8", Default: statement.DefaultExpression},
		},
		{
			name: "add column generated stored",
			sql:  "ALTER TABLE t ADD COLUMN total numeric GENERATED ALWAYS AS (price * qty) STORED",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "total", NewType: "numeric", GeneratedStored: true},
		},
		{
			name: "add column inline unique",
			sql:  "ALTER TABLE t ADD COLUMN c int UNIQUE",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "int4",
				InlineConstraints: []statement.ConstraintKind{statement.ConstraintUnique}},
		},
		{
			name: "add column inline primary key",
			sql:  "ALTER TABLE t ADD COLUMN c int PRIMARY KEY",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "int4",
				InlineConstraints: []statement.ConstraintKind{statement.ConstraintPrimaryKey}},
		},
		{
			name: "add column inline foreign key",
			sql:  "ALTER TABLE t ADD COLUMN c int REFERENCES parent (id)",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "int4",
				InlineConstraints: []statement.ConstraintKind{statement.ConstraintForeignKey}},
		},
		{
			name: "add column inline check",
			sql:  "ALTER TABLE t ADD COLUMN c int CHECK (c > 0)",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "int4",
				InlineConstraints: []statement.ConstraintKind{statement.ConstraintCheck}},
		},
		{
			name: "add column inline check with constant default",
			sql:  "ALTER TABLE t ADD COLUMN c int DEFAULT 0 CHECK (c > 0)",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "int4",
				Default:           statement.DefaultConstant,
				InlineConstraints: []statement.ConstraintKind{statement.ConstraintCheck}},
		},
		{
			name: "add column not null carries no inline constraint",
			sql:  "ALTER TABLE t ADD COLUMN c int NOT NULL DEFAULT 0",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "int4",
				Default: statement.DefaultConstant, DeclaresNotNull: true},
		},
		{
			name: "add column of a domain declares no not null",
			sql:  "ALTER TABLE t ADD COLUMN c app.positive_qty",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "c", NewType: "positive_qty", NewTypeSchema: "app"},
		},
		{
			name: "drop column",
			sql:  "ALTER TABLE t DROP COLUMN age",
			want: statement.Op{Kind: statement.OpDropColumn, Column: "age"},
		},
		{
			name: "drop column cascade",
			sql:  "ALTER TABLE t DROP COLUMN age CASCADE",
			want: statement.Op{Kind: statement.OpDropColumn, Column: "age", Cascade: true},
		},
		{
			name: "drop column restrict",
			sql:  "ALTER TABLE t DROP COLUMN age RESTRICT",
			want: statement.Op{Kind: statement.OpDropColumn, Column: "age"},
		},
		{
			name: "alter type with mods",
			sql:  "ALTER TABLE t ALTER COLUMN name TYPE varchar(100)",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "name", NewType: "varchar", NewTypeMods: []int32{100}},
		},
		{
			name: "alter type to an array",
			sql:  "ALTER TABLE t ALTER COLUMN tags TYPE varchar(100)[]",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "tags", NewType: "varchar", NewTypeMods: []int32{100}, NewTypeArray: true},
		},
		{
			name: "alter type to an array spelled ARRAY",
			sql:  "ALTER TABLE t ALTER COLUMN tags TYPE text ARRAY",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "tags", NewType: "text", NewTypeArray: true},
		},
		{
			name: "alter type to a schema-qualified type",
			sql:  "ALTER TABLE t ALTER COLUMN email TYPE app.text",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "email", NewType: "text", NewTypeSchema: "app"},
		},
		{
			name: "alter type qualified with pg_catalog",
			sql:  "ALTER TABLE t ALTER COLUMN email TYPE pg_catalog.text",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "email", NewType: "text"},
		},
		{
			name: "add column of an array type",
			sql:  "ALTER TABLE t ADD COLUMN tags text[]",
			want: statement.Op{Kind: statement.OpAddColumn, Column: "tags", NewType: "text", NewTypeArray: true},
		},
		{
			name: "alter type with using",
			sql:  "ALTER TABLE t ALTER COLUMN doc TYPE jsonb USING doc::jsonb",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "doc", NewType: "jsonb", HasUsing: true},
		},
		{
			name: "alter type pg_catalog qualified stays bare",
			sql:  "ALTER TABLE t ALTER COLUMN name TYPE pg_catalog.varchar(100)",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "name", NewType: "varchar", NewTypeMods: []int32{100}},
		},
		{
			name: "alter type SQL-standard spelling stays bare",
			sql:  "ALTER TABLE t ALTER COLUMN name TYPE character varying(100)",
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "name", NewType: "varchar", NewTypeMods: []int32{100}},
		},
		{
			name: "alter type with a collation",
			sql:  `ALTER TABLE t ALTER COLUMN name TYPE text COLLATE "C"`,
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "name", NewType: "text", NewTypeCollation: "C", NewTypeCollationName: statement.QualifiedName{Name: "C"}},
		},
		{
			name: "alter type with a schema-qualified collation",
			sql:  `ALTER TABLE t ALTER COLUMN name TYPE text COLLATE pg_catalog."C"`,
			want: statement.Op{Kind: statement.OpAlterColumnType, Column: "name", NewType: "text", NewTypeCollation: "pg_catalog.C", NewTypeCollationName: statement.QualifiedName{Schema: "pg_catalog", Name: "C"}},
		},
		{
			name: "set default",
			sql:  "ALTER TABLE t ALTER COLUMN age SET DEFAULT 1",
			want: statement.Op{Kind: statement.OpSetDefault, Column: "age"},
		},
		{
			name: "drop default",
			sql:  "ALTER TABLE t ALTER COLUMN age DROP DEFAULT",
			want: statement.Op{Kind: statement.OpDropDefault, Column: "age"},
		},
		{
			name: "set generated always",
			sql:  "ALTER TABLE t ALTER COLUMN id SET GENERATED ALWAYS",
			want: statement.Op{Kind: statement.OpSetIdentity, Column: "id", IdentityAlways: true},
		},
		{
			name: "set generated by default",
			sql:  "ALTER TABLE t ALTER COLUMN id SET GENERATED BY DEFAULT",
			want: statement.Op{Kind: statement.OpSetIdentity, Column: "id"},
		},
		{
			name: "set generated beside a sequence option is unrecognized",
			sql:  "ALTER TABLE t ALTER COLUMN id SET GENERATED ALWAYS SET INCREMENT BY 2",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
		{
			name: "set a sequence option alone is unrecognized",
			sql:  "ALTER TABLE t ALTER COLUMN id SET INCREMENT BY 2",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
		{
			name: "set not null",
			sql:  "ALTER TABLE t ALTER COLUMN age SET NOT NULL",
			want: statement.Op{Kind: statement.OpSetNotNull, Column: "age"},
		},
		{
			name: "drop not null",
			sql:  "ALTER TABLE t ALTER COLUMN age DROP NOT NULL",
			want: statement.Op{Kind: statement.OpDropNotNull, Column: "age"},
		},
		{
			name: "set statistics",
			sql:  "ALTER TABLE t ALTER COLUMN age SET STATISTICS 500",
			want: statement.Op{Kind: statement.OpSetColumnOptions, Column: "age"},
		},
		{
			name: "set column option",
			sql:  "ALTER TABLE t ALTER COLUMN age SET (n_distinct = 100)",
			want: statement.Op{Kind: statement.OpSetColumnOptions, Column: "age"},
		},
		{
			name: "set storage",
			sql:  "ALTER TABLE t ALTER COLUMN age SET STORAGE PLAIN",
			want: statement.Op{Kind: statement.OpSetColumnOptions, Column: "age", ColumnStorage: true},
		},
		{
			name: "rename column",
			sql:  "ALTER TABLE t RENAME COLUMN a TO b",
			want: statement.Op{Kind: statement.OpRenameColumn, Column: "a", Name: "b"},
		},
		{
			name: "rename table",
			sql:  "ALTER TABLE t RENAME TO t2",
			want: statement.Op{Kind: statement.OpRenameTable, Name: "t2"},
		},
		{
			name: "rename index",
			sql:  "ALTER INDEX i RENAME TO i2",
			want: statement.Op{Kind: statement.OpRenameIndex, Name: "i2"},
		},
		{
			name: "alter type add value",
			sql:  "ALTER TYPE mood ADD VALUE 'calm' BEFORE 'sad'",
			want: statement.Op{Kind: statement.OpAddEnumValue, Name: "calm"},
		},
		{
			name: "alter type add value if not exists",
			sql:  "ALTER TYPE mood ADD VALUE IF NOT EXISTS 'calm'",
			want: statement.Op{Kind: statement.OpAddEnumValue, Name: "calm", IfNotExists: true},
		},
		{
			name: "create enum type",
			sql:  "CREATE TYPE app.mood AS ENUM ('happy', 'sad')",
			want: statement.Op{Kind: statement.OpCreateEnumType, Name: "mood"},
		},
		{
			name: "alter type rename value is unrecognized",
			sql:  "ALTER TYPE mood RENAME VALUE 'sad' TO 'blue'",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
		{
			name: "alter type renaming the empty label is unrecognized",
			sql:  "ALTER TYPE mood RENAME VALUE '' TO 'blue'",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
		{
			name: "alter type add value next to the empty label is unrecognized",
			sql:  "ALTER TYPE mood ADD VALUE 'calm' AFTER ''",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
		{
			name: "set schema",
			sql:  "ALTER TABLE t SET SCHEMA s2",
			want: statement.Op{Kind: statement.OpSetSchema, Name: "s2"},
		},
		{
			name: "set tablespace",
			sql:  "ALTER TABLE t SET TABLESPACE fast",
			want: statement.Op{Kind: statement.OpSetTablespace, Name: "fast"},
		},
		{
			name: "set rel options",
			sql:  "ALTER TABLE t SET (fillfactor = 70)",
			want: statement.Op{Kind: statement.OpSetRelOptions, RelOptions: []string{"fillfactor"}},
		},
		{
			name: "reset rel options",
			sql:  "ALTER TABLE t RESET (fillfactor, toast.autovacuum_enabled)",
			want: statement.Op{Kind: statement.OpSetRelOptions, RelOptions: []string{"fillfactor", "toast.autovacuum_enabled"}},
		},
		{
			name: "add primary key",
			sql:  "ALTER TABLE t ADD CONSTRAINT t_pkey PRIMARY KEY (id)",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "t_pkey", Constraint: statement.ConstraintPrimaryKey, Columns: []string{"id"}},
		},
		{
			name: "add unique with every index attribute",
			sql:  "ALTER TABLE t ADD CONSTRAINT k UNIQUE NULLS NOT DISTINCT (a) INCLUDE (b) WITH (fillfactor = 70) USING INDEX TABLESPACE fast DEFERRABLE INITIALLY DEFERRED",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "k", Constraint: statement.ConstraintUnique, Columns: []string{"a"},
				IncludeColumns: []string{"b"}, NullsNotDistinct: true, Deferrable: true, InitiallyDeferred: true,
				IndexTablespace: "fast", IndexStorageParams: []statement.StorageParam{{Name: "fillfactor", Value: "70", HasValue: true}}},
		},
		{
			name: "add unique with storage parameters spelled every way",
			sql:  "ALTER TABLE t ADD CONSTRAINT k UNIQUE (a) WITH (fillfactor = 70, deduplicate_items = off, x = 'it''s', y = 1.5, z = true, bare)",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "k", Constraint: statement.ConstraintUnique, Columns: []string{"a"},
				IndexStorageParams: []statement.StorageParam{
					{Name: "fillfactor", Value: "70", HasValue: true},
					{Name: "deduplicate_items", Value: "off", HasValue: true},
					{Name: "x", Value: "it's", HasValue: true},
					{Name: "y", Value: "1.5", HasValue: true},
					{Name: "z", Value: "true", HasValue: true},
					{Name: "bare"},
				}},
		},
		{
			name: "add unique with a storage parameter whose value is a qualified name",
			sql:  "ALTER TABLE t ADD CONSTRAINT k UNIQUE (a) WITH (x = s.y)",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "k", Constraint: statement.ConstraintUnique, Columns: []string{"a"},
				IndexOptionsUnrenderable: true},
		},
		{
			name: "add unique with a backslash in a storage parameter",
			sql:  `ALTER TABLE t ADD CONSTRAINT k UNIQUE (a) WITH (x = 'a\b')`,
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "k", Constraint: statement.ConstraintUnique, Columns: []string{"a"},
				IndexOptionsUnrenderable: true},
		},
		{
			name: "add unique using index",
			sql:  "ALTER TABLE t ADD CONSTRAINT u UNIQUE USING INDEX u_idx",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "u", Constraint: statement.ConstraintUnique, UsingIndex: true, Indexes: []string{"u_idx"}},
		},
		{
			name: "add check not valid",
			sql:  "ALTER TABLE t ADD CONSTRAINT c CHECK (age > 0) NOT VALID",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "c", Constraint: statement.ConstraintCheck, NotValid: true},
		},
		{
			name: "add foreign key",
			sql:  "ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (pid) REFERENCES p (id)",
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "fk", Constraint: statement.ConstraintForeignKey,
				AddedForeignKey: &statement.ForeignKeyClause{
					Columns: []string{"pid"}, RefTable: "p", RefColumns: []string{"id"},
					Match: "s", OnUpdate: "a", OnDelete: "a",
				}},
		},
		{
			// Every clause the grammar lets a foreign key carry, each
			// read into its own field with the codes pg_constraint uses.
			name: "add foreign key with every clause",
			sql: `ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (a, b)
				REFERENCES s.p (x, y) MATCH FULL
				ON UPDATE CASCADE ON DELETE SET NULL (b)
				DEFERRABLE INITIALLY DEFERRED NOT VALID`,
			want: statement.Op{Kind: statement.OpAddConstraint, Name: "fk", Constraint: statement.ConstraintForeignKey, NotValid: true,
				AddedForeignKey: &statement.ForeignKeyClause{
					Columns: []string{"a", "b"}, RefSchema: "s", RefTable: "p", RefColumns: []string{"x", "y"},
					Match: "f", OnUpdate: "c", OnDelete: "n", DeleteSetColumns: []string{"b"},
					Deferrable: true, InitiallyDeferred: true,
				}},
		},
		{
			name: "validate constraint",
			sql:  "ALTER TABLE t VALIDATE CONSTRAINT c",
			want: statement.Op{Kind: statement.OpValidateConstraint, Name: "c"},
		},
		{
			name: "drop constraint",
			sql:  "ALTER TABLE t DROP CONSTRAINT c",
			want: statement.Op{Kind: statement.OpDropConstraint, Name: "c"},
		},
		{
			name: "drop constraint cascade",
			sql:  "ALTER TABLE t DROP CONSTRAINT c CASCADE",
			want: statement.Op{Kind: statement.OpDropConstraint, Name: "c", Cascade: true},
		},
		{
			name: "attach partition",
			sql:  "ALTER TABLE t ATTACH PARTITION p FOR VALUES FROM (1) TO (10)",
			want: statement.Op{Kind: statement.OpAttachPartition},
		},
		{
			name: "detach partition",
			sql:  "ALTER TABLE t DETACH PARTITION p",
			want: statement.Op{Kind: statement.OpDetachPartition},
		},
		{
			name: "detach partition concurrently",
			sql:  "ALTER TABLE t DETACH PARTITION p CONCURRENTLY",
			want: statement.Op{Kind: statement.OpDetachPartition, Concurrent: true},
		},
		{
			name: "create index",
			sql:  "CREATE INDEX i ON t (a)",
			want: statement.Op{Kind: statement.OpCreateIndex, Name: "i"},
		},
		{
			name: "create unique index concurrently",
			sql:  "CREATE UNIQUE INDEX CONCURRENTLY i ON t (a)",
			want: statement.Op{Kind: statement.OpCreateIndex, Name: "i", Concurrent: true, Unique: true},
		},
		{
			name: "create index if not exists",
			sql:  "CREATE INDEX IF NOT EXISTS i ON t (a)",
			want: statement.Op{Kind: statement.OpCreateIndex, Name: "i", IfNotExists: true},
		},
		{
			name: "create index with a tablespace",
			sql:  "CREATE INDEX i ON t (a) TABLESPACE fast",
			want: statement.Op{Kind: statement.OpCreateIndex, Name: "i", Tablespace: "fast"},
		},
		{
			name: "drop index",
			sql:  "DROP INDEX i",
			want: statement.Op{Kind: statement.OpDropIndex, Name: "i", Indexes: []string{"i"}},
		},
		{
			name: "drop index concurrently",
			sql:  "DROP INDEX CONCURRENTLY i",
			want: statement.Op{Kind: statement.OpDropIndex, Name: "i", Indexes: []string{"i"}, Concurrent: true},
		},
		{
			name: "drop index cascade",
			sql:  "DROP INDEX i CASCADE",
			want: statement.Op{Kind: statement.OpDropIndex, Name: "i", Indexes: []string{"i"}, Cascade: true},
		},
		{
			name: "reindex",
			sql:  "REINDEX INDEX i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i"},
		},
		{
			name: "reindex concurrently",
			sql:  "REINDEX INDEX CONCURRENTLY i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i", Concurrent: true},
		},
		{
			name: "reindex with concurrently true",
			sql:  "REINDEX (CONCURRENTLY TRUE) INDEX i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i", Concurrent: true},
		},
		{
			name: "reindex with concurrently 1",
			sql:  "REINDEX (CONCURRENTLY 1) INDEX i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i", Concurrent: true},
		},
		{
			name: "reindex with concurrently false",
			sql:  "REINDEX (CONCURRENTLY false) INDEX i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i"},
		},
		{
			name: "reindex with concurrently off",
			sql:  "REINDEX (CONCURRENTLY Off) INDEX i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i"},
		},
		{
			name: "reindex with concurrently 0",
			sql:  "REINDEX (CONCURRENTLY 0) INDEX i",
			want: statement.Op{Kind: statement.OpReindex, Name: "i"},
		},
		{
			name: "create table",
			sql:  "CREATE TABLE t (id int PRIMARY KEY)",
			want: statement.Op{Kind: statement.OpCreateTable},
		},
		{
			name: "create table if not exists",
			sql:  "CREATE TABLE IF NOT EXISTS t (id int)",
			want: statement.Op{Kind: statement.OpCreateTable, IfNotExists: true},
		},
		{
			name: "create table partition of",
			sql:  "CREATE TABLE t PARTITION OF parent FOR VALUES FROM (1) TO (10)",
			want: statement.Op{Kind: statement.OpCreateTable, PartitionOf: true},
		},
		{
			name: "create table inherits",
			sql:  "CREATE TABLE t (id int) INHERITS (parent)",
			want: statement.Op{Kind: statement.OpCreateTable, Inherits: true},
		},
		{
			name: "create table like",
			sql:  "CREATE TABLE t (LIKE src INCLUDING ALL)",
			want: statement.Op{Kind: statement.OpCreateTable, Like: true},
		},
		{
			name: "create table of type",
			sql:  "CREATE TABLE t OF ty",
			want: statement.Op{Kind: statement.OpCreateTable, OfType: true},
		},
		{
			name: "unrecognized statement",
			sql:  "VACUUM FULL t",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
		{
			name: "unrecognized subcommand",
			sql:  "ALTER TABLE t ENABLE ROW LEVEL SECURITY",
			want: statement.Op{Kind: statement.OpUnrecognized},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseOneOp(t, tc.sql))
		})
	}
}

// Describe must render the type modifier, the array marker, the schema,
// and the collation: each distinguishes changes that route in opposite
// directions — a widen (varchar(100), native) from a narrow (varchar(30),
// copy-and-swap), text from a text array, the built-in text from a user
// type named text, text from text under another collation — and a label
// that drops one would render them identically.
func TestDescribeRendersTypeModifiers(t *testing.T) {
	cases := []struct {
		sql  string
		want string
	}{
		{"ALTER TABLE t ALTER COLUMN v TYPE varchar(100)", "ALTER COLUMN v TYPE varchar(100)"},
		{"ALTER TABLE t ALTER COLUMN p TYPE numeric(12,2)", "ALTER COLUMN p TYPE numeric(12,2)"},
		{"ALTER TABLE t ALTER COLUMN v TYPE text", "ALTER COLUMN v TYPE text"},
		{"ALTER TABLE t ALTER COLUMN v TYPE varchar(50)[]", "ALTER COLUMN v TYPE varchar(50)[]"},
		{"ALTER TABLE t ALTER COLUMN v TYPE app.text", "ALTER COLUMN v TYPE app.text"},
		{`ALTER TABLE t ALTER COLUMN v TYPE text COLLATE "C"`, "ALTER COLUMN v TYPE text COLLATE C"},
		{`ALTER TABLE t ALTER COLUMN v TYPE varchar(50)[] COLLATE pg_catalog."POSIX"`, "ALTER COLUMN v TYPE varchar(50)[] COLLATE pg_catalog.POSIX"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, parseOneOp(t, tc.sql).Describe(), tc.sql)
	}
}

func TestParseOpsMultipleSubcommands(t *testing.T) {
	ops, err := statement.ParseOps("ALTER TABLE t ADD COLUMN a int, DROP COLUMN b")
	require.NoError(t, err)
	require.Len(t, ops, 2)
	assert.Equal(t, statement.OpAddColumn, ops[0].Kind)
	assert.Equal(t, statement.OpDropColumn, ops[1].Kind)
}

// A constraint's WITH list takes plain option names only: the grammar
// rejects a namespaced one such as toast.fillfactor, which only a table's
// reloptions accept, so no namespace reaches the storage parameters.
func TestParseOpsRejectsANamespacedConstraintOption(t *testing.T) {
	_, err := statement.ParseOps("ALTER TABLE t ADD CONSTRAINT k UNIQUE (a) WITH (toast.fillfactor = 70)")
	require.ErrorContains(t, err, `syntax error at or near "."`)
}

func TestParseOpsRejectsMultipleStatements(t *testing.T) {
	_, err := statement.ParseOps("SELECT 1; SELECT 2")
	assert.ErrorIs(t, err, statement.ErrNotOneStatement)
}

func TestConcurrentlyRewrites(t *testing.T) {
	// The rewrite contract is syntactic: the result must parse back with
	// the concurrency flag set. Exact deparser wording is not a contract.
	for _, sql := range []string{
		"CREATE INDEX i ON t (a)",
		"DROP INDEX i",
		"REINDEX INDEX i",
		"ALTER TABLE t DETACH PARTITION p",
	} {
		t.Run(sql, func(t *testing.T) {
			safer, err := statement.Concurrently(sql)
			require.NoError(t, err)
			op := parseOneOp(t, safer)
			assert.True(t, op.Concurrent, "rewritten statement must be concurrent: %s", safer)
		})
	}
}

// A REINDEX with CONCURRENTLY switched off is rewritten to the concurrent
// rebuild by replacing the option, never by adding a second one, which the
// server refuses as a conflicting option.
func TestConcurrentlyReplacesADisabledReindexOption(t *testing.T) {
	for _, sql := range []string{"REINDEX (CONCURRENTLY false) INDEX i", "REINDEX (VERBOSE, CONCURRENTLY 0) INDEX i"} {
		t.Run(sql, func(t *testing.T) {
			safer, err := statement.Concurrently(sql)
			require.NoError(t, err)
			assert.True(t, parseOneOp(t, safer).Concurrent, "rewritten statement must be concurrent: %s", safer)
			assert.Equal(t, 1, strings.Count(strings.ToUpper(safer), "CONCURRENTLY"), "one CONCURRENTLY option: %s", safer)
			if strings.Contains(sql, "VERBOSE") {
				assert.Contains(t, strings.ToUpper(safer), "VERBOSE", "other options survive: %s", safer)
			}
		})
	}
}

func TestConcurrentlyRefusesOtherStatements(t *testing.T) {
	_, err := statement.Concurrently("ALTER TABLE t ADD COLUMN a int")
	assert.ErrorIs(t, err, statement.ErrNotRewritable)
}

func TestAddNotValidRewritesNamedCheck(t *testing.T) {
	safer, name, err := statement.AddNotValid("ALTER TABLE t ADD CONSTRAINT c CHECK (age > 0)", statement.ConstraintNaming{})
	require.NoError(t, err)
	assert.Equal(t, "c", name)
	op := parseOneOp(t, safer)
	assert.True(t, op.NotValid, "rewritten constraint must be NOT VALID: %s", safer)
}

func TestAddNotValidRefusals(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"primary key", "ALTER TABLE t ADD CONSTRAINT p PRIMARY KEY (id)"},
		{"not an add constraint", "ALTER TABLE t DROP COLUMN a"},
		{"multiple subcommands", "ALTER TABLE t ADD CONSTRAINT c CHECK (a > 0), DROP COLUMN b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := statement.AddNotValid(tc.sql, statement.ConstraintNaming{})
			assert.ErrorIs(t, err, statement.ErrNotValidNotApplicable)
		})
	}
}

// A CHECK replaced under its own name in one statement keeps the drop and
// gains NOT VALID on the add, so the swap stays one brief statement and the
// rows are read by the VALIDATE that follows it. Nothing else of the
// statement changes.
func TestReplaceCheckNotValidMarksTheAddNotValid(t *testing.T) {
	sql := `ALTER TABLE app.moderation_reports
		DROP CONSTRAINT moderation_reports_status_check,
		ADD CONSTRAINT moderation_reports_status_check CHECK (status IN ('open', 'processing', 'closed'))`

	safer, name, err := statement.ReplaceCheckNotValid(sql)
	require.NoError(t, err)
	assert.Equal(t, "moderation_reports_status_check", name)
	assert.Equal(t, "ALTER TABLE app.moderation_reports "+
		"DROP CONSTRAINT moderation_reports_status_check, "+
		"ADD CONSTRAINT moderation_reports_status_check CHECK (status IN ('open', 'processing', 'closed')) NOT VALID", safer)
}

// NO INHERIT survives the rewrite: the replaced CHECK still stops at the
// table, as the submitted statement asked.
func TestReplaceCheckNotValidKeepsNoInherit(t *testing.T) {
	sql := `ALTER TABLE t
		DROP CONSTRAINT t_qty_check,
		ADD CONSTRAINT t_qty_check CHECK (qty > 0) NO INHERIT`

	safer, _, err := statement.ReplaceCheckNotValid(sql)
	require.NoError(t, err)
	assert.Equal(t, "ALTER TABLE t DROP CONSTRAINT t_qty_check, ADD CONSTRAINT t_qty_check CHECK (qty > 0) NO INHERIT NOT VALID", safer)
}

// Only the exact DROP-then-ADD CHECK shape under one name is rewritten;
// every other statement is refused typed, so the planner keeps its refusal.
func TestReplaceCheckNotValidRefusals(t *testing.T) {
	cases := []struct {
		name string
		sql  string
	}{
		{"a lone add", `ALTER TABLE t ADD CONSTRAINT c CHECK (a > 0)`},
		{"another name", `ALTER TABLE t
			DROP CONSTRAINT c,
			ADD CONSTRAINT d CHECK (a > 0)`},
		{"an unnamed add", `ALTER TABLE t
			DROP CONSTRAINT c,
			ADD CHECK (a > 0)`},
		{"the add written first", `ALTER TABLE t
			ADD CONSTRAINT c CHECK (a > 0),
			DROP CONSTRAINT c`},
		{"already NOT VALID", `ALTER TABLE t
			DROP CONSTRAINT c,
			ADD CONSTRAINT c CHECK (a > 0) NOT VALID`},
		{"a foreign key", `ALTER TABLE t
			DROP CONSTRAINT c,
			ADD CONSTRAINT c FOREIGN KEY (a) REFERENCES u (id)`},
		{"a CASCADE drop", `ALTER TABLE t
			DROP CONSTRAINT c CASCADE,
			ADD CONSTRAINT c CHECK (a > 0)`},
		{"a third command", `ALTER TABLE t
			DROP CONSTRAINT c,
			ADD CONSTRAINT c CHECK (a > 0),
			DROP COLUMN b`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := statement.ReplaceCheckNotValid(tc.sql)
			assert.ErrorIs(t, err, statement.ErrNotValidNotApplicable)
		})
	}
}

// A drop-index operation names what it discards: the label carries the
// (qualified) index name so a destructive decision is never anonymous.
func TestParseOpsDropIndexCapturesName(t *testing.T) {
	ops, err := statement.ParseOps("DROP INDEX app.orders_legacy_idx")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.Equal(t, statement.OpDropIndex, ops[0].Kind)
	assert.Equal(t, "app.orders_legacy_idx", ops[0].Name)
	assert.Equal(t, "DROP INDEX app.orders_legacy_idx", ops[0].Describe())
	assert.Equal(t, []string{"orders_legacy_idx"}, ops[0].Indexes, "Indexes carries each name unqualified")

	multi, err := statement.ParseOps("DROP INDEX a_idx, b_idx")
	require.NoError(t, err)
	require.Len(t, multi, 1)
	assert.Equal(t, "a_idx, b_idx", multi[0].Name)
	assert.Equal(t, []string{"a_idx", "b_idx"}, multi[0].Indexes)
}

// An unnamed CREATE INDEX labels cleanly, without a dangling space.
func TestDescribeUnnamedCreateIndexHasNoTrailingSpace(t *testing.T) {
	ops, err := statement.ParseOps("CREATE INDEX ON t (c)")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.Equal(t, "CREATE INDEX", ops[0].Describe())
}

// ALTER TABLE ONLY stops at the named table, so every operation of the
// statement carries Only; without it the operations recurse.
func TestParseOpsRecordsOnly(t *testing.T) {
	ops, err := statement.ParseOps("ALTER TABLE ONLY t DROP COLUMN a, DROP CONSTRAINT t_b_key")
	require.NoError(t, err)
	require.Len(t, ops, 2)
	assert.True(t, ops[0].Only)
	assert.True(t, ops[1].Only)

	ops, err = statement.ParseOps("ALTER TABLE t DROP COLUMN a")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.False(t, ops[0].Only)
}

// A live collation as schemadiff renders it, schema-qualified and
// quote_ident-quoted, reads back into the name and schema a COLLATE clause
// gives, so the two compare without splitting either on its dots.
func TestParseCollationName(t *testing.T) {
	for in, want := range map[string]statement.QualifiedName{
		`pg_catalog."C"`:     {Schema: "pg_catalog", Name: "C"},
		`app."names.v1"`:     {Schema: "app", Name: "names.v1"},
		`"C"`:                {Name: "C"},
		`pg_catalog.default`: {Schema: "pg_catalog", Name: "default"},
	} {
		got, err := statement.ParseCollationName(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	_, err := statement.ParseCollationName(`"C" COLLATE "POSIX"`)
	require.Error(t, err)
}
