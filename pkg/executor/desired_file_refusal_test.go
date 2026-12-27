package executor_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// Every refusal of a desired file is one a consumer that does not import
// pkg/migrate can name: the file's author fixes it by editing the file (or,
// for a missing schema, the request), so retrying it unchanged reproduces it.
// The cases are listed here rather than read from DesiredFileSentinels and
// DesiredShapeSentinels so that a sentinel dropped from either set fails.
func TestIsDesiredFileRefusalAcceptsEveryRefusal(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"a second CREATE TABLE", &statement.SecondTableError{SQL: "CREATE TABLE b (id int)"}},
		{"a partition declared beside its parent", &statement.SecondTableError{SQL: "CREATE TABLE p1 PARTITION OF p DEFAULT", Partition: true}},
		{"a statement the file may not hold", &statement.DisallowedStatementError{SQL: "INSERT INTO t VALUES (1)", Kind: statement.KindDataChange}},
		{"an enum type beside a table", &statement.EnumTypeFileError{SQL: "CREATE TABLE t (id int)"}},
		{"an empty enum label", fmt.Errorf("statement 1: %w", statement.ErrEnumLabel)},
		{"a sequence beside a table", &statement.SequenceFileError{SQL: "CREATE TABLE t (id int)"}},
		{"a sequence option the file may not set", fmt.Errorf("statement 1: %w", statement.ErrSequenceOption)},
		{"a partition of a live parent", fmt.Errorf("plan: %w", schemadiff.ErrDesiredPartitionOf)},
		{"an inheritance child of a live parent", fmt.Errorf("plan: %w", schemadiff.ErrDesiredInherits)},
		{"a constraint declared twice", fmt.Errorf("plan: %w", schemadiff.ErrDesiredConstraintMerged)},
		{"an expression whose text never settles", fmt.Errorf("plan: %w", schemadiff.ErrExpressionUnsettled)},
		{"a statement the server rejects", fmt.Errorf("plan: %w", schemadiff.ErrDesiredStatementRejected)},
		{"a foreign key into a schema the request does not allow", fmt.Errorf("plan: %w", schemadiff.ErrForeignKeySchemaNotAllowed)},
		{"an application object in an extension schema", fmt.Errorf("plan: %w", schemadiff.ErrNonExtensionObject)},
		{"a TABLESPACE on a partitioned table's index", fmt.Errorf("plan: %w", executor.ErrPartitionedIndexTablespace)},
		{"a change the diff does not derive", fmt.Errorf("plan: %w", &schemadiff.UnsupportedChangeError{Cause: schemadiff.CausePersistence})},
		{"a schema that does not exist", fmt.Errorf("plan: %w", preflight.ErrSchemaNotFound)},
		{"several refused statements", &statement.RefusedStatementsError{Refusals: []statement.Refusal{
			{Statement: 2, Err: &statement.SecondTableError{SQL: "CREATE TABLE b (id int)"}},
			{Statement: 3, Err: &statement.DisallowedStatementError{SQL: "CREATE VIEW v AS SELECT 1", Kind: statement.KindCatalogWork}},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, executor.IsDesiredFileRefusal(tt.err))
		})
	}
}

// An input error, an operational failure, and a refusal another front door
// classifies are not refusals of the desired file: a consumer reports them
// as the error they are.
func TestIsDesiredFileRefusalTurnsDownEveryOtherError(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"a syntax error", fmt.Errorf("%w: syntax error at or near \"TABLE\"", statement.ErrParseDesired)},
		{"a schema-qualified name", fmt.Errorf("statement 1: %w", statement.ErrQualifiedName)},
		{"a foreign key into a system schema", fmt.Errorf("statement 1: %w", statement.ErrForeignKeyIntoSystemSchema)},
		{"a disallowed statement that does not carry its kind", fmt.Errorf("%w: locate statement", statement.ErrDisallowedStatement)},
		{"a disallowed statement of a kind the file admits", &statement.DisallowedStatementError{SQL: "CREATE TABLE t (id int)", Kind: statement.KindCreateTable}},
		{"a foreign key to a table that does not exist", fmt.Errorf("plan: %w", schemadiff.ErrReferencedTableNotFound)},
		{"an untyped unsupported change", fmt.Errorf("plan: %w", schemadiff.ErrUnsupportedChange)},
		{"an unsupported change with a cause outside the closed set", &schemadiff.UnsupportedChangeError{Cause: "not-a-cause"}},
		{"a policy that reads its table back", fmt.Errorf("%w: %w", executor.ErrRowSecurityRefused, executor.ErrPolicyRecursion)},
		{"an operational failure", errors.New("connection reset by peer")},
		{"no refused statements", &statement.RefusedStatementsError{}},
		{"a refused statement beside an input error", &statement.RefusedStatementsError{Refusals: []statement.Refusal{
			{Statement: 1, Err: fmt.Errorf("%w: public.t", statement.ErrQualifiedName)},
			{Statement: 2, Err: &statement.SecondTableError{SQL: "CREATE TABLE b (id int)"}},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.False(t, executor.IsDesiredFileRefusal(tt.err))
		})
	}
}
