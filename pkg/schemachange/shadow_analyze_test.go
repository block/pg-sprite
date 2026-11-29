package schemachange

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
)

// An ANALYZE that ran out of its budgets or that the server rejected is
// best effort and stops nothing; a refusal, a lost table lock, or an ended
// context stops the run with the ANALYZE's own cause, since the next step
// would stop on it anyway. A refusal wrapped further up still stops it.
func TestAnalyzeStopsRunOnlyForCausesTheRunCannotGoOnFrom(t *testing.T) {
	lockTimeout := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	replaced := refuse(CauseRelationReplaced, nil, "shadow is relation 2, the build proved 1")
	ended, cancel := context.WithCancel(t.Context())
	cancel()

	cases := []struct {
		name    string
		ended   bool
		lockErr error
		err     error
		stops   bool
	}{
		{name: "lock budget ran out", err: lockTimeout, stops: false},
		{name: "statement budget ran out", err: &pgconn.PgError{Code: "57014"}, stops: false},
		{name: "shadow replaced under its name", err: replaced, stops: true},
		{name: "refusal wrapped", err: fmt.Errorf("analyze shadow: %w", replaced), stops: true},
		{name: "table lock lost", lockErr: errors.New("lock session closed"), err: lockTimeout, stops: true},
		{name: "context ended", ended: true, err: context.Canceled, stops: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			if c.ended {
				ctx = ended
			}
			assert.Equal(t, c.stops, analyzeStopsRun(ctx, c.lockErr, c.err))
		})
	}
}
