package dbconn_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/dbconn"
)

func TestRetryable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil is not retryable", nil, false},
		{"lock_not_available is retryable", &pgconn.PgError{Code: "55P03"}, true},
		{"deadlock_detected is retryable", &pgconn.PgError{Code: "40P01"}, true},
		{"serialization_failure is retryable", &pgconn.PgError{Code: "40001"}, true},
		{"connection_exception class is retryable", &pgconn.PgError{Code: "08006"}, true},
		{"syntax_error is not retryable", &pgconn.PgError{Code: "42601"}, false},
		{"undefined_table is not retryable", &pgconn.PgError{Code: "42P01"}, false},
		{"plain error is not retryable", errors.New("boom"), false},
		{"wrapped pg error is classified", wrap(&pgconn.PgError{Code: "55P03"}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dbconn.Retryable(tt.err))
		})
	}
}

func wrap(err error) error { return errors.Join(errors.New("context"), err) }
