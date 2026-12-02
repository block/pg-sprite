package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDesiredAdmitsTableAndIndexes(t *testing.T) {
	ds, err := ParseDesired(`create table events (
  id bigint primary key,
  name varchar(50) not null
);
create index events_name_idx on events (name);`)
	require.NoError(t, err)

	assert.Equal(t, "events", ds.Table())
	statements := ds.Statements()
	require.Len(t, statements, 2)
	assert.Equal(t, KindCreateTable, statements[0].Kind())
	assert.Equal(t, "CREATE TABLE events (id bigint PRIMARY KEY, name varchar(50) NOT NULL)", statements[0].SQL())
	assert.Equal(t, KindCreateIndex, statements[1].Kind())
	assert.Equal(t, "CREATE INDEX events_name_idx ON events USING btree (name)", statements[1].SQL())
}

// A desired file may list an index before its table; Statements must
// return execution order — the CREATE TABLE first — because every
// consumer replays the slice verbatim and an index cannot be built
// before its table exists.
func TestParseDesiredOrdersTableFirst(t *testing.T) {
	ds, err := ParseDesired(`create index events_name_idx on events (name);
create table events (id bigint primary key, name varchar(50) not null);
create index events_id_idx on events (id);`)
	require.NoError(t, err)

	statements := ds.Statements()
	require.Len(t, statements, 3)
	assert.Equal(t, KindCreateTable, statements[0].Kind())
	assert.Equal(t, KindCreateIndex, statements[1].Kind())
	assert.Equal(t, "CREATE INDEX events_name_idx ON events USING btree (name)", statements[1].SQL(),
		"indexes keep their input order after the hoisted CREATE TABLE")
	assert.Equal(t, KindCreateIndex, statements[2].Kind())
	assert.Equal(t, "CREATE INDEX events_id_idx ON events USING btree (id)", statements[2].SQL())
}

// Statements returns a copy: mutating the returned slice must not change
// what a later caller observes, so a validated DesiredSchema stays valid.
func TestDesiredSchemaStatementsIsDefensiveCopy(t *testing.T) {
	ds, err := ParseDesired("CREATE TABLE events (id bigint PRIMARY KEY);\n" +
		"CREATE INDEX events_id_idx ON events (id);")
	require.NoError(t, err)

	got := ds.Statements()
	require.Len(t, got, 2)
	got[0] = Statement{}
	got[1] = Statement{}

	again := ds.Statements()
	require.Len(t, again, 2)
	assert.Equal(t, KindCreateTable, again[0].Kind())
	assert.Equal(t, KindCreateIndex, again[1].Kind())
}

func TestParseDesiredRefusals(t *testing.T) {
	tests := []struct {
		name    string
		sql     string
		wantErr error
	}{
		{"empty input", "", ErrEmptyDesired},
		{"comment only", "-- nothing here", ErrEmptyDesired},
		{"no create table", "CREATE INDEX i ON t (c)", ErrNoCreateTable},
		{"two create tables", "CREATE TABLE a (id int); CREATE TABLE b (id int)", ErrMultipleCreateTables},
		{"dml", "CREATE TABLE t (id int); DELETE FROM t", ErrDisallowedStatement},
		{"alter table", "CREATE TABLE t (id int); ALTER TABLE t ADD COLUMN c int", ErrDisallowedStatement},
		{"drop", "CREATE TABLE t (id int); DROP TABLE other", ErrDisallowedStatement},
		{"qualified table", "CREATE TABLE prod.t (id int)", ErrQualifiedName},
		{"qualified index", "CREATE TABLE t (id int); CREATE INDEX i ON prod.t (id)", ErrQualifiedName},
		{"concurrent index", "CREATE TABLE t (id int); CREATE INDEX CONCURRENTLY i ON t (id)", ErrConcurrentIndex},
		{"index on another table", "CREATE TABLE t (id int); CREATE INDEX i ON other (id)", ErrWrongIndexTarget},
		{"foreign key into pg_catalog", "CREATE TABLE child (id int PRIMARY KEY, c oid REFERENCES pg_catalog.pg_class(oid))", ErrForeignKeyIntoSystemSchema},
		{"foreign key into a temporary schema", "CREATE TABLE child (id int PRIMARY KEY, pid int REFERENCES pg_temp_3.parent(id))", ErrForeignKeyIntoSystemSchema},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDesired(tt.sql)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestParseDesiredRefusesConcurrentIndexBeforePlanning(t *testing.T) {
	_, err := ParseDesired("CREATE TABLE t (id int); CREATE INDEX CONCURRENTLY i ON t (id)")
	require.ErrorIs(t, err, ErrConcurrentIndex)
}

func TestParseDesiredRefusesInvalidSQL(t *testing.T) {
	_, err := ParseDesired("CREATE TABEL t (id int)")
	require.Error(t, err)
}

func TestQualify(t *testing.T) {
	got, err := Qualify("CREATE INDEX i ON t USING btree (c)", "s1")
	require.NoError(t, err)
	assert.Equal(t, "CREATE INDEX i ON s1.t USING btree (c)", got)

	got, err = Qualify("CREATE TABLE t (id int)", "s1")
	require.NoError(t, err)
	assert.Equal(t, "CREATE TABLE s1.t (id int)", got)

	got, err = Qualify("ALTER TABLE t ADD COLUMN c int", "s1")
	require.NoError(t, err)
	assert.Equal(t, "ALTER TABLE s1.t ADD COLUMN c int", got)
}

// A CREATE TABLE's unqualified foreign-key references are qualified with
// its target, column-level and table-level alike, so the key binds the
// referenced table in the target schema whatever the session's search_path.
// A qualified reference is left as written.
func TestQualifyQualifiesCreateTableForeignKeyReferences(t *testing.T) {
	got, err := Qualify("CREATE TABLE orders (id int PRIMARY KEY, user_id int REFERENCES users (id), "+
		"parent_id int, FOREIGN KEY (parent_id) REFERENCES orders (id), other_id int REFERENCES s2.other (id))", "s1")
	require.NoError(t, err)
	assert.Equal(t, "CREATE TABLE s1.orders (id int PRIMARY KEY, user_id int REFERENCES s1.users (id), "+
		"parent_id int, FOREIGN KEY (parent_id) REFERENCES s1.orders (id), other_id int REFERENCES s2.other (id))", got)

	got, err = Qualify("CREATE TABLE s1.orders (user_id int REFERENCES users (id))", "")
	require.NoError(t, err)
	assert.Equal(t, "CREATE TABLE orders (user_id int REFERENCES users (id))", got, "an unqualified reference stays unqualified")
}

// Stripping is the inverse of qualifying: a planned CREATE TABLE goes back to
// the desired form ParseDesired accepts, while a reference to another schema
// keeps its schema so ParseDesired still refuses it.
func TestQualifyStripsReferencesInTheTargetsOwnSchema(t *testing.T) {
	desired := "CREATE TABLE orders (id int PRIMARY KEY, user_id int REFERENCES users (id))"
	planned, err := Qualify(desired, "s1")
	require.NoError(t, err)
	got, err := Qualify(planned, "")
	require.NoError(t, err)
	assert.Equal(t, desired, got)
	_, err = ParseDesired(got)
	require.NoError(t, err)

	got, err = Qualify("CREATE TABLE s1.orders (user_id int REFERENCES s2.users (id))", "")
	require.NoError(t, err)
	assert.Equal(t, "CREATE TABLE orders (user_id int REFERENCES s2.users (id))", got)
	ds, err := ParseDesired(got)
	require.NoError(t, err)
	assert.Empty(t, ds.ReferencedTables())
	assert.Equal(t, []TableName{{Schema: "s2", Name: "users"}}, ds.ForeignReferencedTables())
}

// A foreign key into another schema is admitted by the parse and listed
// apart from the target schema's own references; whether a plan may reach
// that schema is the caller's decision, made when the scratch build runs.
func TestParseDesiredListsForeignReferencesApart(t *testing.T) {
	ds, err := ParseDesired(`CREATE TABLE profiles (
		id uuid PRIMARY KEY REFERENCES auth.users (id) ON DELETE CASCADE,
		team_id int REFERENCES teams (id),
		owner uuid REFERENCES auth.users (id),
		bucket text REFERENCES storage.buckets (id)
	)`)
	require.NoError(t, err)
	assert.Equal(t, []string{"teams"}, ds.ReferencedTables())
	assert.Equal(t, []TableName{{Schema: "auth", Name: "users"}, {Schema: "storage", Name: "buckets"}}, ds.ForeignReferencedTables())
}

func TestSystemSchema(t *testing.T) {
	for _, schema := range []string{"pg_catalog", "information_schema", "pg_toast", "pg_temp", "pg_temp_12", "pg_toast_temp_12"} {
		assert.True(t, SystemSchema(schema), schema)
	}
	for _, schema := range []string{"public", "auth", "storage", "pg_temporary", "pgtemp_1"} {
		assert.False(t, SystemSchema(schema), schema)
	}
}

func TestQualifyEmptySchemaStripsQualification(t *testing.T) {
	got, err := Qualify("CREATE INDEX i ON s1.t USING btree (c)", "")
	require.NoError(t, err)
	assert.Equal(t, "CREATE INDEX i ON t USING btree (c)", got)
}

func TestQualifyRefusesOtherStatements(t *testing.T) {
	_, err := Qualify("DROP INDEX i", "s1")
	require.ErrorIs(t, err, ErrDisallowedStatement)

	_, err = Qualify("CREATE TABLE a (id int); CREATE TABLE b (id int)", "s1")
	require.ErrorIs(t, err, ErrNotOneStatement)
}

func TestParseOneRecognizesCreateTable(t *testing.T) {
	st, err := ParseOne("CREATE TABLE prod.events (id int)")
	require.NoError(t, err)
	assert.Equal(t, KindCreateTable, st.Kind())
	assert.Equal(t, "prod", st.Schema())
	assert.Equal(t, "events", st.Table())
}

// Extension schemas are an explicit, ordered list the caller sets on a
// parsed file. A copy carries them; the original and the returned slice
// stay independent, and an empty list clears them.
func TestDesiredSchemaWithExtensionSchemas(t *testing.T) {
	ds, err := ParseDesired("CREATE TABLE events (id bigint PRIMARY KEY, email citext)")
	require.NoError(t, err)
	assert.Empty(t, ds.ExtensionSchemas())

	widened, err := ds.WithExtensionSchemas("extensions", "util")
	require.NoError(t, err)
	assert.Equal(t, []string{"extensions", "util"}, widened.ExtensionSchemas())
	assert.Empty(t, ds.ExtensionSchemas(), "the original keeps its empty list")
	assert.Equal(t, ds.Statements(), widened.Statements())

	got := widened.ExtensionSchemas()
	got[0] = "public"
	assert.Equal(t, []string{"extensions", "util"}, widened.ExtensionSchemas(), "the returned slice is a copy")

	cleared, err := widened.WithExtensionSchemas()
	require.NoError(t, err)
	assert.Empty(t, cleared.ExtensionSchemas())
}

func TestDesiredSchemaWithExtensionSchemasRefusals(t *testing.T) {
	ds, err := ParseDesired("CREATE TABLE events (id bigint PRIMARY KEY)")
	require.NoError(t, err)
	for name, schemas := range map[string][]string{
		"empty name":         {""},
		"duplicate":          {"extensions", "extensions"},
		"pg_catalog":         {"pg_catalog"},
		"pg_temp":            {"pg_temp"},
		"pg_toast":           {"extensions", "pg_toast"},
		"information_schema": {"information_schema"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ds.WithExtensionSchemas(schemas...)
			require.ErrorIs(t, err, ErrExtensionSchema)
		})
	}
}

// A table declared with PARTITION BY holds no rows itself, so a consumer
// creating one needs to know it is partitioned.
func TestDesiredSchemaReportsAPartitionedTable(t *testing.T) {
	ds, err := ParseDesired(`
CREATE TABLE visits (
  id bigint,
  at timestamptz NOT NULL
)
PARTITION BY RANGE (at);`)
	require.NoError(t, err)

	assert.True(t, ds.Partitioned())
	assert.False(t, ds.PartitionOf())
}

// A partition of another table is not itself partitioned unless it declares
// a partition key of its own.
func TestDesiredSchemaReportsAPartitionAsNotPartitioned(t *testing.T) {
	ds, err := ParseDesired(`
CREATE TABLE visits_2026
  PARTITION OF visits
  FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');`)
	require.NoError(t, err)

	assert.False(t, ds.Partitioned())
	assert.True(t, ds.PartitionOf())
}

// A partition that declares its own partition key is both a partition and
// partitioned, and each accessor reports its own clause.
func TestDesiredSchemaReportsAPartitionedPartition(t *testing.T) {
	ds, err := ParseDesired(`
CREATE TABLE visits_2026
  PARTITION OF visits
  FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')
  PARTITION BY LIST (id);`)
	require.NoError(t, err)

	assert.True(t, ds.Partitioned())
	assert.True(t, ds.PartitionOf())
}

// A plain table is neither partitioned nor a partition.
func TestDesiredSchemaReportsAPlainTableAsNotPartitioned(t *testing.T) {
	ds, err := ParseDesired(`
CREATE TABLE visits (
  id bigint PRIMARY KEY
);`)
	require.NoError(t, err)

	assert.False(t, ds.Partitioned())
	assert.False(t, ds.PartitionOf())
}

// ColumnTypes lists each column type once, in declaration order: an array by
// its element type, a qualified type with its schema, and a keyword type the
// grammar qualifies with pg_catalog unqualified.
func TestDesiredColumnTypes(t *testing.T) {
	ds, err := ParseDesired(`CREATE TABLE shipments (
		id bigint PRIMARY KEY,
		ship_to addresses,
		history addresses[],
		status billing.ship_status,
		note varchar(40)
	);`)
	require.NoError(t, err)

	assert.Equal(t, []TypeName{
		{Name: "int8"},
		{Name: "addresses"},
		{Schema: "billing", Name: "ship_status"},
		{Name: "varchar"},
	}, ds.ColumnTypes())
}
