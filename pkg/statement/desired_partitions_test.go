package statement

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file of CREATE TABLE ... PARTITION OF statements for one parent is
// admitted through the partitions front door, comments and all: it offers
// the partitions as planner input in file order, names the parent, and offers
// no table, row security, or enum type.
func TestParseDesiredFileAdmitsAPartitionsFile(t *testing.T) {
	file, err := ParseDesiredFile(`-- The static layout; a partition manager adds later monthlies.
CREATE TABLE events_p_past PARTITION OF events
    FOR VALUES FROM (MINVALUE) TO ('2026-01-01');
CREATE TABLE events_p2026_01 PARTITION OF events
    FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
/* the catch-all */
CREATE TABLE events_p_future PARTITION OF events
    FOR VALUES FROM ('2026-02-01') TO (MAXVALUE);
`)
	require.NoError(t, err)

	partitions, ok := file.Partitions()
	require.True(t, ok)
	assert.Equal(t, "events", partitions.Parent())
	assert.Equal(t, "events", file.Table())
	got := partitions.Partitions()
	require.Len(t, got, 3)
	assert.Equal(t, []string{"events_p_past", "events_p2026_01", "events_p_future"}, []string{got[0].Name, got[1].Name, got[2].Name})
	// The statement is the deparser's canonical form, which spells MINVALUE
	// in lower case; PostgreSQL reads both the same.
	assert.Equal(t, "CREATE TABLE events_p_past PARTITION OF events FOR VALUES FROM (minvalue) TO ('2026-01-01')", got[0].Statement.SQL())
	assert.Len(t, file.Statements(), 3)

	_, isTable := file.Schema()
	_, isRowSecurity := file.RowSecurity()
	_, isEnum := file.EnumType()
	assert.False(t, isTable || isRowSecurity || isEnum, "exactly one front door admits the file")
}

// A partitions file refuses every statement it cannot plan, each with a typed
// cause and its own text: a statement that is not a partition, a partition
// of a second parent, a name declared twice, a DEFAULT partition, a
// partition with a PARTITION BY of its own, and a clause the online create
// of a partition does not take.
func TestParseDesiredFileRefusesWhatAPartitionsFileCannotPlan(t *testing.T) {
	tests := []struct {
		name  string
		sql   string
		stmt  string
		cause error
	}{
		{"an index beside the partitions",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2);\nCREATE INDEX log_p1_id ON log_p1 (id);",
			"CREATE INDEX log_p1_id ON log_p1 USING btree (id)", ErrPartitionsFileStatement},
		{"a second parent",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2);\nCREATE TABLE audit_p1 PARTITION OF audit FOR VALUES FROM (1) TO (2);",
			"CREATE TABLE audit_p1 PARTITION OF audit FOR VALUES FROM (1) TO (2)", ErrPartitionsParent},
		{"a name declared twice",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2);\nCREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (2) TO (3);",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (2) TO (3)", ErrPartitionListedTwice},
		{"a DEFAULT partition",
			"CREATE TABLE log_rest PARTITION OF log DEFAULT;",
			"CREATE TABLE log_rest PARTITION OF log DEFAULT", ErrDesiredDefaultPartition},
		{"a sub-partitioned partition",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2) PARTITION BY LIST (kind);",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2) PARTITION BY LIST (kind)", ErrDesiredSubpartition},
		{"a tablespace",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2) TABLESPACE fast;",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2) TABLESPACE fast", ErrCreatePartitionShape},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseDesiredFile(tt.sql)
			require.ErrorIs(t, err, tt.cause)
			refused, ok := errors.AsType[*PartitionsFileError](err)
			require.True(t, ok, "the refusal carries the statement: %v", err)
			assert.Equal(t, tt.stmt, refused.SQL)
		})
	}
}

// A partitions file's names are schema-relative, as a table file's are: a
// qualified partition or parent is an input error, not a refusal.
func TestParseDesiredFileRefusesAQualifiedPartitionName(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE app.log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2);",
		"CREATE TABLE log_p1 PARTITION OF app.log FOR VALUES FROM (1) TO (2);",
	} {
		_, err := ParseDesiredFile(sql)
		require.ErrorIs(t, err, ErrQualifiedName, sql)
	}
}

// A file that declares the parent beside its partitions stays a table file,
// so the refusal names the partition and says it belongs in a partitions
// file of its own.
func TestParseDesiredFileKeepsAParentWithItsPartitionsATableFile(t *testing.T) {
	_, err := ParseDesiredFile("CREATE TABLE log (id int) PARTITION BY RANGE (id);\n" +
		"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2);")
	require.ErrorIs(t, err, ErrDesiredPartitions)
	_, isPartitionsFile := errors.AsType[*PartitionsFileError](err)
	assert.False(t, isPartitionsFile)
}

// Qualify qualifies a partition's parent with the target schema, as it does
// a foreign-key reference, so a planned partition attaches to the parent in
// that schema whatever the session's search_path; stripping reverses it.
func TestQualifyQualifiesAPartitionsParent(t *testing.T) {
	const desired = "CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2)"
	qualified, err := Qualify(desired, "app")
	require.NoError(t, err)
	assert.Equal(t, "CREATE TABLE app.log_p1 PARTITION OF app.log FOR VALUES FROM (1) TO (2)", qualified)

	stripped, err := Qualify(qualified, "")
	require.NoError(t, err)
	assert.Equal(t, desired, stripped)
}
