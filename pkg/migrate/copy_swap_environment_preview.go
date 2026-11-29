package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// copySwapRunPreflightVerdict is copySwapPreflightVerdict for a run: a
// table refused for its shape also lists, after its shape causes, the
// environment causes preflight.PreviewCopySwapEnvironment finds, each
// marked advisory. The environment check needs the shape proof and runs
// only once the shape passes, so without the preview an operator who fixed
// every shape would learn on the next run that a live run needs wal_level =
// logical, a setting that takes a server restart. A run that blocks the
// table's writes decodes no WAL, so it is previewed nothing. A preview read
// that fails is returned as the error, like a preflight read that fails:
// the refusal is not reported without what it would have listed.
func copySwapRunPreflightVerdict(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, o CopySwapOptions, preflightErr error) (verdict.Verdict, error) {
	v, err := copySwapPreflightVerdict(st, preflightErr)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if _, shape := errors.AsType[*preflight.UnsupportedCopySwapShapeError](preflightErr); !shape {
		return v, nil
	}
	return previewCopySwapEnvironment(ctx, pool, v, st.Schema(), st.Table(), o)
}

// PreviewCopySwapEnvironment adds to a refusal [AdmitCopySwapPartitioning]
// returned the advisory environment causes [Run] lists beside the same
// shape refusal, read the same way, so a dry run reports the verdict the
// apply reports. Of o it reads only BlockWrites: a run that blocks the
// table's writes decodes no WAL and is previewed nothing. A verdict that
// lists no shape causes is returned unchanged. st and schema are the ones
// AdmitCopySwapPartitioning was given. A non-nil error is a read that could
// not finish, as for AdmitCopySwapPartitioning.
func PreviewCopySwapEnvironment(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, refused verdict.Verdict, o CopySwapOptions) (verdict.Verdict, error) {
	if len(refused.Causes) == 0 {
		return refused, nil
	}
	if st.Schema() != "" {
		schema = st.Schema()
	}
	if schema == "" {
		return verdict.Verdict{}, fmt.Errorf("preview copy-and-swap environment for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	return previewCopySwapEnvironment(ctx, pool, refused, schema, st.Table(), o)
}

// previewCopySwapEnvironment reads the preview for schema.table and appends
// it to the shape refusal v.
func previewCopySwapEnvironment(ctx context.Context, pool *pgxpool.Pool, v verdict.Verdict, schema, table string, o CopySwapOptions) (verdict.Verdict, error) {
	advisories, err := preflight.PreviewCopySwapEnvironment(ctx, pool, schema, table, o.environment().LogicalDecoding)
	if err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	return withCopySwapEnvironmentPreview(v, advisories)
}

// withCopySwapEnvironmentPreview appends the advisories to a shape
// refusal's causes, each under the class its cause declares and marked
// advisory, and names them in the detail, which is what a reader of the
// text rendering sees. The verdict's own cause and class stay the first
// shape cause's. A cause outside the closed set fails closed, as a shape
// cause does.
func withCopySwapEnvironmentPreview(v verdict.Verdict, advisories []preflight.CopySwapEnvironmentAdvisory) (verdict.Verdict, error) {
	if len(advisories) == 0 {
		return v, nil
	}
	parts := make([]string, len(advisories))
	for i, a := range advisories {
		r, ok := copySwapPreflightRefusal(a.Cause)
		if !ok {
			return verdict.Verdict{}, fmt.Errorf("%w: copy-and-swap environment preview lists unclassified cause %q",
				executor.ErrInvariantViolation, a.Cause)
		}
		v.Causes = append(v.Causes, verdict.RefusalCause{
			Cause:    r.Cause(),
			Class:    r.Class(),
			Detail:   a.Detail,
			NextStep: a.NextStep,
			Advisory: true,
		})
		parts[i] = fmt.Sprintf("%s: %s", a.Cause, a.Detail)
	}
	v.Detail += "; a preview of the environment check, which runs once the shape passes, also found: " + strings.Join(parts, ". ")
	return v, nil
}
