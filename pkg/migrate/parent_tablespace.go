package migrate

import (
	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/verdict"
)

// describeParentTablespace marks an executed verdict whose statement set the
// tablespace of a partitioned parent (planner.Decision's
// PartitionDefaultTablespace), and leaves v unchanged when it set none. The
// server records the tablespace on the parent as the default for partitions
// created later and moves no existing partition or index, which a reader of
// "executed" would otherwise take to mean the table moved. PostgreSQL takes
// one SET TABLESPACE per statement, so the first such decision is the only
// one.
func describeParentTablespace(v *verdict.Verdict, plan planner.Plan) {
	for _, d := range plan.Decisions {
		if d.PartitionDefaultTablespace == "" {
			continue
		}
		v.PartitionDefaultTablespace = pgx.Identifier{d.PartitionDefaultTablespace}.Sanitize()
		v.Detail += "; the partitioned table now records " + v.PartitionDefaultTablespace +
			" as the tablespace for partitions created later, and no existing partition or index was moved; " +
			"moving one is a SET TABLESPACE on that partition, a rewrite pg-sprite does not carry online"
		return
	}
}
