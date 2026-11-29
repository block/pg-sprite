package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// copySwapPreviewNote ends the next step of every advisory cause, since
// each is listed beside a refusal of the table's shape.
const copySwapPreviewNote = "this is a preview: the full environment check runs once the table's shape passes"

// copySwapRunPreflightVerdict is copySwapPreflightVerdict for a run: a
// table refused for its shape also lists, after its shape causes, the
// environment causes preflight.PreviewCopySwapEnvironment finds, each
// marked advisory. The environment check needs the shape proof and runs
// only once the shape passes, so without the preview an operator who fixed
// every shape would learn on the next run that a live run needs wal_level =
// logical, a setting that takes a server restart. A run that blocks the
// table's writes decodes no WAL, so it is previewed nothing.
func copySwapRunPreflightVerdict(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, o CopySwapOptions, preflightErr error) (verdict.Verdict, error) {
	v, err := copySwapPreflightVerdict(st, preflightErr)
	if err != nil {
		return verdict.Verdict{}, err
	}
	if _, shape := errors.AsType[*preflight.UnsupportedCopySwapShapeError](preflightErr); !shape {
		return v, nil
	}
	return previewCopySwapEnvironment(ctx, pool, v, st.Schema(), st.Table(), o.environment().LogicalDecoding)
}

// refuseCopySwapRunPlan is refuseCopySwapPlan for desired-state admission
// and its dry run: a plan refused for its table's shape also lists, after
// the shape causes, the advisory environment causes a live [Run] lists
// beside the same refusal, and its detail names them the same way.
// Desired-state execution takes no block-writes acknowledgement, so its
// run always decodes WAL and is always previewed.
func refuseCopySwapRunPlan(ctx context.Context, pool *pgxpool.Pool, report plan.Report, first int, preflightErr error, r verdict.Refusal, detail string) (DesiredResult, error) {
	refusal, err := refuseCopySwapPlan(report, first, preflightErr, r, detail)
	if err != nil {
		return DesiredResult{}, err
	}
	if len(refusal.Causes) == 0 {
		return refusal, nil
	}
	previewed, err := previewCopySwapEnvironment(ctx, pool,
		verdict.Verdict{Causes: refusal.Causes, Detail: detail}, report.Schema, report.Table, true)
	if err != nil {
		return DesiredResult{}, err
	}
	refusal.Causes = previewed.Causes
	refusal.Detail = copySwapPlanRefusalDetail(report, first, previewed.Detail)
	return refusal, nil
}

// PreviewCopySwapEnvironment adds to a refusal [AdmitCopySwapPartitioning]
// returned the advisory environment causes [Run] lists beside the same
// shape refusal, read the same way, so a dry run reports the verdict the
// apply reports. blockWrites is true for a run that blocks the table's
// writes, which decodes no WAL and is previewed nothing. A verdict that
// lists no shape causes is returned unchanged. st and schema are the ones
// AdmitCopySwapPartitioning was given. A non-nil error is a schema that
// could not be resolved or an invariant violation; a preview read that
// fails is reported in the verdict's detail, as [Run] reports it.
func PreviewCopySwapEnvironment(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, refused verdict.Verdict, blockWrites bool) (verdict.Verdict, error) {
	if len(refused.Causes) == 0 {
		return refused, nil
	}
	if st.Schema() != "" {
		schema = st.Schema()
	}
	if schema == "" {
		return verdict.Verdict{}, fmt.Errorf("preview copy-and-swap environment for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	return previewCopySwapEnvironment(ctx, pool, refused, schema, st.Table(), !blockWrites)
}

// previewCopySwapEnvironment reads the preview for schema.table and appends
// it to the shape refusal v. The shape refusal is decided before the
// preview reads anything, so a read that fails keeps it and says in its
// detail that the preview could not be read. An invariant violation is
// returned as the error, failing closed.
func previewCopySwapEnvironment(ctx context.Context, pool *pgxpool.Pool, v verdict.Verdict, schema, table string, logicalDecoding bool) (verdict.Verdict, error) {
	advisories, err := preflight.PreviewCopySwapEnvironment(ctx, pool, schema, table, logicalDecoding)
	if errors.Is(err, executor.ErrInvariantViolation) {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	if err != nil {
		v.Detail += fmt.Sprintf("; the preview of the environment check could not be read (%v), so the environment is decided once the shape passes", err)
		return v, nil
	}
	return withCopySwapEnvironmentPreview(v, advisories)
}

// withCopySwapEnvironmentPreview appends the advisories to a shape
// refusal's causes, each under the class its cause declares, marked
// advisory, and with the preview note ending its next step, and names them
// in the detail, which is what a reader of the text rendering sees. The
// verdict's own cause and class stay the first shape cause's. A cause
// outside the closed set fails closed, as a shape cause does.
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
			NextStep: a.NextStep + "; " + copySwapPreviewNote,
			Advisory: true,
		})
		parts[i] = fmt.Sprintf("%s: %s", a.Cause, a.Detail)
	}
	v.Detail += "; a preview of the environment check, which runs once the shape passes, also found: " + strings.Join(parts, ". ")
	return v, nil
}
