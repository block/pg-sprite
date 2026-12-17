package migrate

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A desired file refused before anything is planned gets a refusal verdict
// naming the refused statement, classed as the registry classes its cause:
// a domain file goes to the operator who runs catalog work, a file of
// partitions beside its parent waits on a capability, a partitions file's
// DEFAULT partition waits on a capability while its second parent or index
// is refused by design, and a second unrelated table, a table in
// an enum type file, or a label listed twice is refused by design.
func TestDesiredFileRefusalVerdicts(t *testing.T) {
	tests := []struct {
		name   string
		sql    string
		stmt   string
		class  verdict.Class
		owner  verdict.Owner
		detail string
	}{
		{"domain file", "CREATE DOMAIN email AS text",
			"CREATE DOMAIN email AS text", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator,
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this domain is not allowed in it; nothing was planned or executed"},
		{"enum type in a table file", "CREATE TYPE mood AS ENUM ('happy', 'sad'); CREATE TABLE t (id int)",
			"CREATE TYPE mood AS ENUM ('happy', 'sad')", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator,
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this enum type belongs in a file of its own; nothing was planned or executed"},
		{"enum label listed twice", "CREATE TYPE mood AS ENUM ('happy', 'happy')",
			"unused", verdict.ClassByDesign, "",
			"statement 1: a desired enum type's labels must be distinct, non-empty, and at most 63 bytes: \"happy\" is listed twice; nothing was planned or executed"},
		{"data change", "CREATE TABLE t (id int); INSERT INTO t VALUES (1)",
			"INSERT INTO t VALUES (1)", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDataChangeRunner,
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this statement is not allowed in it; nothing was planned or executed"},
		{"change statement", "CREATE TABLE t (id int); ALTER TABLE t ADD COLUMN c int",
			"ALTER TABLE t ADD COLUMN c int", verdict.ClassByDesign, "",
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this statement is not allowed in it; nothing was planned or executed"},
		{"DEFAULT partition in a partitions file",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2); CREATE TABLE log_rest PARTITION OF log DEFAULT",
			"CREATE TABLE log_rest PARTITION OF log DEFAULT", verdict.ClassCapabilityBoundary, "",
			"a desired partitions file does not declare a DEFAULT partition; nothing was planned or executed"},
		{"second parent in a partitions file",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2); CREATE TABLE audit_p1 PARTITION OF audit FOR VALUES FROM (1) TO (2)",
			"CREATE TABLE audit_p1 PARTITION OF audit FOR VALUES FROM (1) TO (2)", verdict.ClassByDesign, "",
			"a desired partitions file declares the partitions of one parent table; nothing was planned or executed"},
		{"index in a partitions file",
			"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM (1) TO (2); CREATE INDEX log_p1_id ON log_p1 (id)",
			"CREATE INDEX log_p1_id ON log_p1 USING btree (id)", verdict.ClassByDesign, "",
			"a desired partitions file holds only CREATE TABLE ... PARTITION OF statements; nothing was planned or executed"},
		{"renaming the empty enum label", "CREATE TABLE t (id int); ALTER TYPE mood RENAME VALUE '' TO 'blue'",
			"ALTER TYPE mood RENAME VALUE '' TO 'blue'", verdict.ClassCapabilityBoundary, "",
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this enum label change is not allowed in it; nothing was planned or executed"},
		{"second enum type in an enum file", "CREATE TYPE mood AS ENUM ('happy'); CREATE TYPE tone AS ENUM ('calm')",
			"CREATE TYPE tone AS ENUM ('calm')", verdict.ClassByDesign, "",
			"a desired enum type file holds exactly one CREATE TYPE ... AS ENUM, so this enum type belongs in a file of its own; nothing was planned or executed"},
		{"row security in an enum file", "CREATE TYPE mood AS ENUM ('happy'); ALTER TABLE t ENABLE ROW LEVEL SECURITY",
			"ALTER TABLE t ENABLE ROW LEVEL SECURITY", verdict.ClassByDesign, "",
			"a desired enum type file holds exactly one CREATE TYPE ... AS ENUM, so this row security change belongs in its table's file; nothing was planned or executed"},
		{"comment in an enum file", "CREATE TYPE mood AS ENUM ('happy'); COMMENT ON TYPE mood IS 'x'",
			"COMMENT ON TYPE mood IS 'x'", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator,
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this comment is not allowed in it; nothing was planned or executed"},
		{"view in an enum file", "CREATE TYPE mood AS ENUM ('happy'); CREATE VIEW v AS SELECT 1",
			"CREATE VIEW v AS SELECT 1", verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator,
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this view is not allowed in it; nothing was planned or executed"},
		{"label rename in an enum file", "CREATE TYPE mood AS ENUM ('happy'); ALTER TYPE mood RENAME VALUE 'happy' TO 'glad'",
			"ALTER TYPE mood RENAME VALUE 'happy' TO 'glad'", verdict.ClassCapabilityBoundary, "",
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this enum label change is not allowed in it; nothing was planned or executed"},
		{"row security under IF EXISTS in an enum file", "CREATE TYPE mood AS ENUM ('happy'); ALTER TABLE IF EXISTS t ENABLE ROW LEVEL SECURITY",
			"ALTER TABLE IF EXISTS t ENABLE ROW LEVEL SECURITY", verdict.ClassByDesign, "",
			"a desired file holds one CREATE TABLE, its indexes, and its row security, one enum type, one sequence, one extension, or the partitions of one table, so this statement is not allowed in it; nothing was planned or executed"},
		{"two unrelated tables", "CREATE TABLE a (id int); CREATE TABLE b (id int)",
			"CREATE TABLE b (id int)", verdict.ClassByDesign, "",
			"a desired file holds exactly one CREATE TABLE; nothing was planned or executed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := statement.ParseDesiredFile(tt.sql)
			require.Error(t, err)
			v, ok := DesiredFileRefusal(err, "unused")
			require.True(t, ok, "classified: %v", err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, tt.class, v.Class)
			assert.Equal(t, tt.owner, v.Owner)
			assert.Equal(t, tt.stmt, v.Statement)
			assert.Equal(t, tt.detail, v.Detail)
		})
	}
}

// A desired file that refuses several statements still gets one verdict, and
// its class, statement, and detail all describe the same refusal: a partition
// anywhere in the file outranks a statement the file may not hold.
func TestDesiredFileRefusalOfSeveralStatementsDescribesOne(t *testing.T) {
	_, err := statement.ParseDesiredFile("CREATE TABLE log (id int, at date) PARTITION BY RANGE (at);\n" +
		"COMMENT ON TABLE log IS 'events';\n" +
		"CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');\n")
	require.Error(t, err)
	refused, ok := errors.AsType[*statement.RefusedStatementsError](err)
	require.True(t, ok, "%v", err)
	require.Len(t, refused.Refusals, 2, "the comment and the partition are both reported")

	v, ok := DesiredFileRefusal(err, "unused")
	require.True(t, ok)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Equal(t, "CREATE TABLE log_p1 PARTITION OF log FOR VALUES FROM ('2026-01-01') TO ('2026-02-01')", v.Statement)
	assert.Equal(t, "a desired file holds exactly one CREATE TABLE, and a table's partitions belong in a partitions file of their own; nothing was planned or executed", v.Detail)
	require.Len(t, v.RefusedStatements, 2, "the verdict lists both refused statements")
	assert.Equal(t, []int{2, 3}, []int{v.RefusedStatements[0].Line, v.RefusedStatements[1].Line})
	assert.Equal(t, []int{2, 3}, []int{v.RefusedStatements[0].Statement, v.RefusedStatements[1].Statement})
	assert.Contains(t, v.RefusedStatements[0].Detail, "COMMENT ON TABLE log")
}

// A file that refuses a single statement takes a verdict that names it, with
// no list of refused statements.
func TestDesiredFileRefusalOfOneStatementListsNone(t *testing.T) {
	_, err := statement.ParseDesiredFile("CREATE TABLE t (id int);\nCOMMENT ON TABLE t IS 'x';\n")
	v, ok := DesiredFileRefusal(err, "unused")
	require.True(t, ok, "%v", err)
	assert.Equal(t, "COMMENT ON TABLE t IS 'x'", v.Statement)
	assert.Empty(t, v.RefusedStatements)
}

// A file that refuses a statement and also declares no table for its other
// statements says both in its verdict, so a CLI user adds the table and fixes
// the statement in one edit.
func TestDesiredFileRefusalNamesAMissingTableBesideItsRefusal(t *testing.T) {
	_, err := statement.ParseDesiredFile("CREATE INDEX orders_placed_at ON orders (placed_at);\nALTER TABLE orders ADD COLUMN note text;\n")
	v, ok := DesiredFileRefusal(err, "unused")
	require.True(t, ok, "%v", err)
	assert.Equal(t, "ALTER TABLE orders ADD COLUMN note text", v.Statement)
	assert.Contains(t, v.Detail, "the file also declares no CREATE TABLE")
	assert.True(t, strings.HasSuffix(v.Detail, "; nothing was planned or executed"), v.Detail)

	_, err = statement.ParseDesiredFile("CREATE TABLE t (id int);\nCOMMENT ON TABLE t IS 'x';\n")
	v, ok = DesiredFileRefusal(err, "unused")
	require.True(t, ok, "%v", err)
	assert.NotContains(t, v.Detail, "declares no CREATE TABLE", "a file with its table says nothing about a missing one")
}

// An input error outranks every refusal beside it: the file takes no verdict,
// so its author sees the input error rather than a refusal that hides it.
func TestDesiredFileRefusalLeavesAnInputErrorBesideARefusalAlone(t *testing.T) {
	_, err := statement.ParseDesiredFile("CREATE TABLE public.t (id int);\nCOMMENT ON TABLE t IS 'x';\n")
	require.ErrorIs(t, err, statement.ErrQualifiedName)
	require.ErrorIs(t, err, statement.ErrDisallowedStatement)
	_, ok := DesiredFileRefusal(err, "")
	assert.False(t, ok, "the qualified table name is an input error: %v", err)
}

// When a second table precedes a partition, the verdict still describes the
// partition: its class decides the file's verdict, so its statement and
// detail do too, not the earlier table's.
func TestDesiredFileRefusalDescribesThePartitionAfterASecondTable(t *testing.T) {
	_, err := statement.ParseDesiredFile("CREATE TABLE a (id int);\n" +
		"CREATE TABLE b (id int);\n" +
		"CREATE TABLE p PARTITION OF a DEFAULT;\n")
	require.Error(t, err)
	refused, ok := errors.AsType[*statement.RefusedStatementsError](err)
	require.True(t, ok, "%v", err)
	require.Len(t, refused.Refusals, 2, "the second table and the partition are both reported")

	v, ok := DesiredFileRefusal(err, "unused")
	require.True(t, ok)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Equal(t, "CREATE TABLE p PARTITION OF a DEFAULT", v.Statement)
	assert.Equal(t, "a desired file holds exactly one CREATE TABLE, and a table's partitions belong in a partitions file of their own; nothing was planned or executed", v.Detail)
}

// A planner refusal of the desired table carries no statement of its own, so
// the verdict names the statement the caller passes.
func TestDesiredFileRefusalNamesTheCallersStatementForAPlannerRefusal(t *testing.T) {
	err := fmt.Errorf("desired table %q: %w", "log_p1", schemadiff.ErrDesiredPartitionOf)
	v, ok := DesiredFileRefusal(err, "CREATE TABLE log_p1 PARTITION OF log DEFAULT")
	require.True(t, ok)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Equal(t, "CREATE TABLE log_p1 PARTITION OF log DEFAULT", v.Statement)
	assert.Equal(t, err.Error()+"; nothing was planned or executed", v.Detail)
}

// A syntax error, or an admission rule the registry does not classify, is an
// input error, not a refusal.
func TestDesiredFileRefusalLeavesInputErrorsAlone(t *testing.T) {
	for _, sql := range []string{"CREATE TABEL t (id int)", "CREATE TABLE prod.t (id int)", ""} {
		_, err := statement.ParseDesiredFile(sql)
		require.Error(t, err)
		_, ok := DesiredFileRefusal(err, "")
		assert.False(t, ok, "%q is not a refusal: %v", sql, err)
	}
}

// executor.IsDesiredFileRefusal, which a consumer that does not import this
// package calls, answers every desired refusal and every error beside one
// as the registry classifies it: a sentinel, a statement kind, or a diff
// cause the registry classifies and the predicate turns down, or the other
// way round, fails here. The registry is asked without DesiredFileRefusal's
// own gate on the predicate, so the comparison is not circular.
func TestIsDesiredFileRefusalAgreesWithTheRegistry(t *testing.T) {
	var errs []error
	for _, sentinel := range executor.DesiredFileSentinels() {
		errs = append(errs, fmt.Errorf("statement 2: %w", sentinel))
	}
	for _, kind := range statement.Kinds() {
		errs = append(errs, fmt.Errorf("statement 2: %w", &statement.DisallowedStatementError{SQL: "-", Kind: kind}))
	}
	for _, sentinel := range executor.DesiredShapeSentinels() {
		errs = append(errs, fmt.Errorf("plan: %w", sentinel))
	}
	for _, cause := range append(schemadiff.UnsupportedCauses(), "not-a-cause") {
		errs = append(errs, fmt.Errorf("plan: %w", &schemadiff.UnsupportedChangeError{Cause: cause}))
	}
	errs = append(errs,
		&statement.SecondTableError{SQL: "-"},
		&statement.SecondTableError{SQL: "-", Partition: true},
		&statement.EnumTypeFileError{SQL: "-"},
		&statement.SequenceFileError{SQL: "-"},
		fmt.Errorf("plan: %w", preflight.ErrSchemaNotFound),
		fmt.Errorf("plan: %w", schemadiff.ErrUnsupportedChange),
		fmt.Errorf("plan: %w", schemadiff.ErrReferencedTableNotFound),
		fmt.Errorf("statement 1: %w", statement.ErrForeignKeyIntoSystemSchema),
		fmt.Errorf("statement 1: %w", statement.ErrQualifiedName),
		fmt.Errorf("%w: %w", executor.ErrRowSecurityRefused, executor.ErrPolicyRecursion),
		&statement.RefusedStatementsError{},
		&statement.RefusedStatementsError{Refusals: []statement.Refusal{
			{Statement: 1, Err: &statement.SecondTableError{SQL: "-"}},
			{Statement: 2, Err: &statement.DisallowedStatementError{SQL: "-", Kind: statement.KindCatalogWork}},
		}},
		&statement.RefusedStatementsError{Refusals: []statement.Refusal{
			{Statement: 1, Err: statement.ErrQualifiedName},
			{Statement: 2, Err: &statement.SecondTableError{SQL: "-"}},
		}},
	)
	for _, err := range errs {
		decisive := decisiveDesiredRefusal(err)
		_, classified := desiredFileRefusal(decisive)
		if !classified {
			_, classified = desiredPlanRefusal(decisive)
		}
		assert.Equal(t, classified, executor.IsDesiredFileRefusal(err), "%v", err)
		_, ok := DesiredFileRefusal(err, "-")
		assert.Equal(t, classified, ok, "%v", err)
	}
}

// A change the diff does not derive is refused as a desired-file refusal,
// classed by the cause the diff names: a storage parameter, identity
// sequence, or serial sequence type difference is the owner's to change
// directly, a persistence
// change needs a rewrite, and a partitioning difference waits on a
// capability. The detail keeps the diff's message.
func TestDesiredFileRefusalClassesUnsupportedChanges(t *testing.T) {
	model := func(edit func(*schemadiff.Model)) schemadiff.Model {
		m := schemadiff.Model{Table: "events", Columns: []schemadiff.Column{{Name: "id", Type: "bigint", NotNull: true}}}
		edit(&m)
		return m
	}
	identity := func(maxValue int64) func(*schemadiff.Model) {
		return func(m *schemadiff.Model) {
			m.Columns[0].Identity = schemadiff.IdentityAlways
			m.Columns[0].Sequence = &schemadiff.SequenceOptions{
				Type: "bigint", Start: 1, Increment: 1, Min: 1, Max: maxValue, Cache: 1,
			}
		}
	}
	serial := func(sequenceType string) func(*schemadiff.Model) {
		return func(m *schemadiff.Model) {
			m.Columns[0].SequenceOwned = true
			if sequenceType != "" {
				m.Columns[0].Sequence = &schemadiff.SequenceOptions{
					Type: sequenceType, Start: 1, Increment: 1, Min: 1, Max: 2147483647, Cache: 1,
				}
			}
		}
	}
	unchanged := func(*schemadiff.Model) {}
	tests := []struct {
		name    string
		live    schemadiff.Model
		desired schemadiff.Model
		cause   schemadiff.UnsupportedCause
		class   verdict.Class
		reason  verdict.Reason
		owner   verdict.Owner
	}{
		{"storage parameters", model(unchanged), model(func(m *schemadiff.Model) { m.Options = []string{"fillfactor=70"} }),
			schemadiff.CauseStorageParameters, verdict.ClassNoOnlineSafetyProblem, verdict.ReasonUnsupportedStatement, verdict.OwnerDirectOperator},
		{"column storage", model(unchanged), model(func(m *schemadiff.Model) { m.Columns[0].Compression = "pglz" }),
			schemadiff.CauseColumnStorage, verdict.ClassNoOnlineSafetyProblem, verdict.ReasonUnsupportedStatement, verdict.OwnerDirectOperator},
		{"identity sequence", model(identity(9223372036854775807)), model(identity(5000)),
			schemadiff.CauseIdentitySequence, verdict.ClassNoOnlineSafetyProblem, verdict.ReasonUnsupportedStatement, verdict.OwnerDirectOperator},
		{"gaining an identity", model(unchanged), model(func(m *schemadiff.Model) { m.Columns[0].Identity = schemadiff.IdentityAlways }),
			schemadiff.CauseIdentity, verdict.ClassCapabilityBoundary, verdict.ReasonUnsupportedStatement, ""},
		{"losing an identity", model(func(m *schemadiff.Model) { m.Columns[0].Identity = schemadiff.IdentityByDefault }), model(unchanged),
			schemadiff.CauseIdentity, verdict.ClassCapabilityBoundary, verdict.ReasonUnsupportedStatement, ""},
		{"serial sequence type", model(serial("integer")), model(serial("")),
			schemadiff.CauseSerialSequenceType, verdict.ClassNoOnlineSafetyProblem, verdict.ReasonUnsupportedStatement, verdict.OwnerDirectOperator},
		{"persistence", model(unchanged), model(func(m *schemadiff.Model) { m.Unlogged = true }),
			schemadiff.CausePersistence, verdict.ClassCapabilityBoundary, verdict.ReasonRewriteRequired, ""},
		{"partition key", model(unchanged), model(func(m *schemadiff.Model) { m.PartitionKey = "RANGE (id)" }),
			schemadiff.CausePartitionKey, verdict.ClassCapabilityBoundary, verdict.ReasonUnsupportedStatement, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := schemadiff.Diff("public", tt.live, tt.desired)
			require.ErrorIs(t, err, schemadiff.ErrUnsupportedChange)
			refused, isRefusal := errors.AsType[*schemadiff.UnsupportedChangeError](err)
			require.True(t, isRefusal, "the diff names its cause: %v", err)
			assert.Equal(t, tt.cause, refused.Cause)
			v, ok := DesiredFileRefusal(fmt.Errorf("plan: %w", err), "CREATE TABLE events (id bigint NOT NULL)")
			require.True(t, ok, "classified: %v", err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, tt.reason, v.Reason)
			assert.Equal(t, tt.class, v.Class)
			assert.Equal(t, tt.owner, v.Owner)
			assert.Equal(t, "CREATE TABLE events (id bigint NOT NULL)", v.Statement)
			assert.Equal(t, fmt.Sprintf("plan: %v; nothing was planned or executed", err), v.Detail)
		})
	}
}

// A live enum type the file cannot converge is refused as a desired-file
// refusal, classed by its cause: a missing type or a replaced label is the
// owner's to fix directly (CREATE TYPE, ALTER TYPE ... RENAME VALUE), labels
// listed out of live order are the file's to correct, and a name that holds
// another kind of type waits on a capability.
func TestDesiredFileRefusalClassesEnumTypeChanges(t *testing.T) {
	file, err := statement.ParseDesiredFile("CREATE TYPE mood AS ENUM ('happy', 'sad')")
	require.NoError(t, err)
	desired, ok := file.EnumType()
	require.True(t, ok)
	tests := []struct {
		name  string
		err   error
		class verdict.Class
		owner verdict.Owner
	}{
		{"missing type", &schemadiff.UnsupportedChangeError{Cause: schemadiff.CauseEnumTypeMissing},
			verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator},
		{"not an enum", &schemadiff.UnsupportedChangeError{Cause: schemadiff.CauseEnumTypeKind},
			verdict.ClassCapabilityBoundary, ""},
	}
	for _, live := range []struct {
		name   string
		labels []string
		class  verdict.Class
		owner  verdict.Owner
	}{
		{"label replaced", []string{"happy", "meh"}, verdict.ClassNoOnlineSafetyProblem, verdict.OwnerDirectOperator},
		{"labels reordered", []string{"sad", "happy"}, verdict.ClassByDesign, ""},
	} {
		_, diffErr := schemadiff.DiffEnumType(schemadiff.EnumType{Schema: "public", Name: "mood", Labels: live.labels}, desired)
		require.ErrorIs(t, diffErr, schemadiff.ErrUnsupportedChange)
		tests = append(tests, struct {
			name  string
			err   error
			class verdict.Class
			owner verdict.Owner
		}{live.name, diffErr, live.class, live.owner})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sql := desired.Statements()[0].SQL()
			v, ok := DesiredFileRefusal(fmt.Errorf("plan: %w", tt.err), sql)
			require.True(t, ok, "classified: %v", tt.err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, tt.class, v.Class)
			assert.Equal(t, tt.owner, v.Owner)
			assert.Equal(t, sql, v.Statement)
			assert.Equal(t, fmt.Sprintf("plan: %v; nothing was planned or executed", tt.err), v.Detail)
		})
	}
}
