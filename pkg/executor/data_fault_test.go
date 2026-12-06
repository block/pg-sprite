package executor_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// The index build's data-fault rule is a copy of schemachange.IsDataFault,
// since that package imports this one. The two must agree on every
// SQLSTATE, or one failure would get one code on the copy-and-swap path
// and another on the index-build path.
func TestDataFaultRuleMatchesSchemachange(t *testing.T) {
	for _, code := range []string{"22001", "22012", "22P02", "23502", "23503", "23505", "23514", "23P01",
		"40001", "40P01", "42P07", "55006", "57014", "53100", "08006", "XX000", "2", ""} {
		for _, schema := range []string{"s", "pg_catalog"} {
			build := &pgconn.PgError{Code: code, SchemaName: schema}
			own := &executor.InvalidIndexError{Schema: "s", Index: "i", Table: "t", Build: build, Cleanup: executor.ErrBuildLeftInvalidIndex}
			assert.Equal(t, schemachange.IsDataFault(build), executor.OutcomeCode(own) == executor.CodeDataFault, "SQLSTATE %q in schema %q", code, schema)
		}
	}
}

// A native step other than a concurrent index build is a data fault when
// the server's class 22 or 23 error names the relation whose rows it
// rejected, outside pg_catalog, and a VALIDATE CONSTRAINT step is one on
// any class 22 or 23 error outside pg_catalog, since it evaluates only rows:
// every rerun meets the same rows, so the code is permanent. A catalog
// collision, and an error that names no relation at any other step, stay
// execution-failed, which is not permanent.
func TestOutcomeCodeOfANativeStepRowFault(t *testing.T) {
	validateStep := func(err error) error {
		return &executor.SequenceStepError{
			Step: 2, Total: 4, Kind: executor.StepValidateConstraint,
			SQL: "ALTER TABLE s.t VALIDATE CONSTRAINT t_v_not_null",
			Err: err,
		}
	}
	tests := []struct {
		name string
		err  error
		want executor.Code
	}{
		{
			// SET NOT NULL's scaffold CHECK validated over a null row.
			name: "a check violation naming the target table at a validate step",
			err: validateStep(&pgconn.PgError{Code: "23514", SchemaName: "s", TableName: "t",
				ConstraintName: "t_v_not_null"}),
			want: executor.CodeDataFault,
		},
		{
			// A foreign key's validation names the referencing table, the
			// one the statement alters.
			name: "a foreign key violation naming the referencing table",
			err: validateStep(&pgconn.PgError{Code: "23503", SchemaName: "s", TableName: "t",
				ConstraintName: "t_owner_fkey"}),
			want: executor.CodeDataFault,
		},
		{
			name: "a not-null violation of a single attempt naming the table",
			err:  fmt.Errorf("brief attempt: %w", &pgconn.PgError{Code: "23502", SchemaName: "s", TableName: "t", ColumnName: "v"}),
			want: executor.CodeDataFault,
		},
		{
			// An accepted blocking unique or exclusion build over duplicate
			// rows names the table the rows are in.
			name: "a unique violation of a blocking build naming the table",
			err: &executor.BlockingExecutionError{Err: &pgconn.PgError{Code: "23505", SchemaName: "s", TableName: "t",
				ConstraintName: "t_k_idx"}},
			want: executor.CodeDataFault,
		},
		{
			name: "an exclusion violation of a blocking build naming the table",
			err: &executor.BlockingExecutionError{Err: &pgconn.PgError{Code: "23P01", SchemaName: "s", TableName: "t",
				ConstraintName: "t_during_excl"}},
			want: executor.CodeDataFault,
		},
		{
			name: "a value too long for a column of the named table",
			err:  &pgconn.PgError{Code: "22001", SchemaName: "s", TableName: "t", ColumnName: "v"},
			want: executor.CodeDataFault,
		},
		{
			// Another session committed the same relation name first; it
			// clears once that session's object is seen, so it is no row
			// fault.
			name: "a unique violation in pg_class's name index",
			err: validateStep(&pgconn.PgError{Code: "23505", SchemaName: "pg_catalog", TableName: "pg_class",
				ConstraintName: "pg_class_relname_nsp_index"}),
			want: executor.CodeExecutionFailed,
		},
		{
			name: "a unique violation in pg_type's name index",
			err: &pgconn.PgError{Code: "23505", SchemaName: "pg_catalog", TableName: "pg_type",
				ConstraintName: "pg_type_typname_nsp_index"},
			want: executor.CodeExecutionFailed,
		},
		{
			// The server does not say whether a row or the statement's own
			// text raised it.
			name: "an invalid parameter value naming no relation",
			err:  &pgconn.PgError{Code: "22023"},
			want: executor.CodeExecutionFailed,
		},
		{
			// A VALIDATE CONSTRAINT step evaluates only the table's rows,
			// so a CHECK expression raising on one is a row fault even
			// though the server names no relation.
			name: "a division by zero at a validate step",
			err:  validateStep(&pgconn.PgError{Code: "22012"}),
			want: executor.CodeDataFault,
		},
		{
			name: "a failed cast at a validate step",
			err:  validateStep(&pgconn.PgError{Code: "22P02"}),
			want: executor.CodeDataFault,
		},
		{
			// A brief step also runs the statement's own text, which can
			// raise the same error with no row involved.
			name: "a division by zero at a brief step naming no relation",
			err: &executor.SequenceStepError{Step: 1, Total: 1, Kind: executor.StepBrief,
				SQL: "ALTER TABLE s.t ALTER COLUMN v SET DEFAULT 1 / 0", Err: &pgconn.PgError{Code: "22012"}},
			want: executor.CodeExecutionFailed,
		},
		{
			name: "a catalog collision at a validate step",
			err: validateStep(&pgconn.PgError{Code: "23505", SchemaName: "pg_catalog", TableName: "pg_class",
				ConstraintName: "pg_class_relname_nsp_index"}),
			want: executor.CodeExecutionFailed,
		},
		{
			name: "a schema without a table is no relation",
			err:  &pgconn.PgError{Code: "23514", SchemaName: "s", DataTypeName: "positive_int"},
			want: executor.CodeExecutionFailed,
		},
		{
			name: "a deadlock naming the table is outside the data classes",
			err:  validateStep(&pgconn.PgError{Code: "40P01", SchemaName: "s", TableName: "t"}),
			want: executor.CodeExecutionFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code := executor.OutcomeCode(tt.err)
			assert.Equal(t, tt.want, code)
			assert.Equal(t, tt.want == executor.CodeDataFault, code.Permanent())
		})
	}
}
