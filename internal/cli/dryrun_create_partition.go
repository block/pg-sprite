package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// runCreatePartitionDryRun is the dry run of a CREATE TABLE ... PARTITION
// OF the gate admitted, which the apply runs as the online create of a
// partition. It makes the checks the apply makes before it reads the parent
// (migrate.AdmitCreatePartition), refuses a parent that is not partitioned
// as the run does, and plans the statement on the partitioned parent with
// the online-create-partition execution. It reads the parent's refusals
// the run makes before it creates the table (migrate.AdmitCreatePartitionCatalog):
// a DEFAULT partition whose write window --accept-default-write-window does
// not accept, one the exclusion proof cannot prove, and a bound the attach
// cannot prove. Unlike the online attach's dry run, it reads nothing the
// attach decides under its lock, since the table it would attach does not
// exist yet: what the parent requires of the table is the run's.
// A parent that does not exist is reported as a missing table, which exits
// with the refusal code.
func (c *MigrateCmd) runCreatePartitionDryRun(ctx context.Context, out io.Writer, st statement.Statement) error {
	logger := c.diag()
	pool, err := dbconn.NewPool(ctx, c.Config())
	if err != nil {
		return err
	}
	defer pool.Close()

	attach, v, refused, err := migrate.AdmitCreatePartition(ctx, pool, st, c.options(logger))
	if err != nil {
		return err
	}
	if refused {
		return c.emitAlter(out, st, v)
	}
	facts, err := migrate.LiveFacts(ctx, pool, attach)
	if err != nil {
		return err
	}
	canonical, err := statement.Canonical(st.SQL())
	if err != nil {
		return err
	}
	classified, err := planner.Classify(canonical, facts.Classifier)
	if err != nil {
		return err
	}
	routed := router.Route([]planner.Plan{classified})
	logger.Debug("statement routed",
		"route", string(classified.Route), "disposition", string(routed.Disposition))

	report := plan.NewReport(plan.SourceAlter)
	report.CommentsRemoved = st.CommentsRemoved()
	report.Schema = facts.Schema
	report.Table = facts.Table
	report.TableExists = facts.TableExists
	if report.ServerVersion, err = dbconn.ServerVersion(ctx, pool); err != nil {
		return err
	}
	report.Disposition = routed.Disposition
	for _, rs := range routed.Statements {
		ps, err := plan.FromRouted(rs)
		if err != nil {
			return fmt.Errorf("plan statement %q: %w", rs.Statement, err)
		}
		report.Statements = append(report.Statements, ps)
	}
	if !tableMissing(report) {
		// The planner does not read the parent's kind, so a parent that is
		// not partitioned is refused here, as the run refuses it.
		if v, refused := migrate.RefuseCreatePartitionParent(st, attach, facts.Target.Partitioned()); refused {
			return c.emitAlter(out, st, v)
		}
		v, refused, window, err := migrate.AdmitCreatePartitionCatalog(ctx, pool, st, attach, c.options(logger))
		if err != nil {
			return err
		}
		if refused {
			return c.emit(out, v)
		}
		if err := plan.RouteOnlineCreatePartition(&report); err != nil {
			return err
		}
		for i := range report.Statements {
			report.Statements[i].AcceptsDefaultWriteWindow = window == migrate.DefaultWriteWindowAccepted
		}
	}
	report.Fingerprint = report.ComputeFingerprint()

	if c.JSON {
		if err := writeJSON(out, report); err != nil {
			return err
		}
	} else if err := writeDryRunTextWithCopySwapFlags(out, c.palette(out), report, c.copySwapFlags()); err != nil {
		return err
	}
	if report.Disposition != router.DispositionExecute || tableMissing(report) {
		return verdict.ErrRefused
	}
	return nil
}
