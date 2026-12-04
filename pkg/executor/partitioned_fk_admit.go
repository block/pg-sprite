package executor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/preflight"
)

// NeedsPartitionedForeignKeyBuild reports whether the server pool connects
// to needs the partitioned foreign key build to add a foreign key to a
// partitioned table online: true before PostgreSQL 18
// (preflight.PartitionedNotValidForeignKeyMajor), which refuses ADD FOREIGN
// KEY ... NOT VALID on a partitioned table, and false from it, where the
// ordinary NOT VALID then VALIDATE steps add it and the build refuses with
// ErrPartitionedForeignKeyNotValidSupported. A host's route asks it before
// it chooses between the two, so the choice takes no table lock: it reads the
// server version in one bounded read-only transaction on the pool, which
// must come from pkg/dbconn, so a pool with either session budget off is
// refused as every brief step refuses it. The build still checks the server
// under its lock.
//
// The answer is about the server alone, not the statement or the table:
// pair it with AdmitPartitionedForeignKeyShape, or call
// preflight.RoutesToPartitionedForeignKeyBuild when the host already holds
// the server major and the statement. True says only that the server is
// before 18, not that pg-sprite supports it. The boolean means nothing when
// the error is not nil, and a host that gets an error does not route.
func NeedsPartitionedForeignKeyBuild(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var versionNum int
	err := briefTx{pool: pool}.read(ctx, "read the server version", func(ctx context.Context, q querier) error {
		if err := q.QueryRow(ctx, `SELECT pg_catalog.current_setting('server_version_num')::pg_catalog.int4`).Scan(&versionNum); err != nil {
			return fmt.Errorf("read server_version_num: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return partitionedFKBuildNeeded(serverMajorOf(versionNum)), nil
}

// serverMajorOf is the major version a server_version_num names: 170004 is
// 17 and 180000 is 18.
func serverMajorOf(versionNum int) int {
	return versionNum / 10000
}

// partitionedFKBuildNeeded reports whether a server of major version
// serverMajor refuses NOT VALID on a partitioned table's foreign key, so
// only the partitioned foreign key build adds it online.
func partitionedFKBuildNeeded(serverMajor int) bool {
	return serverMajor < preflight.PartitionedNotValidForeignKeyMajor
}

// AdmitPartitionedForeignKey is the catalog half of the partitioned foreign
// key build's admission, for a statement AdmitPartitionedForeignKeyShape
// admitted: a referenced table that is not a plain table (partitioned,
// foreign, a view, or the target itself) or that is a partition of the
// target is refused with ErrPartitionedForeignKeyReferencedTable, and a tree
// holding a foreign table (ErrForeignTablePartition), a partition whose
// detach has not finished (ErrPartitionDetachPending), or a sub-partitioned
// partition (ErrPartitionedForeignKeySubPartitioned) is refused as well, and
// so are an ON DELETE column list on PostgreSQL 14, which has none, and a
// foreign key that names no referenced columns when the referenced table has
// no primary key, a deferrable one, or one of another number of columns
// (ErrPartitionedForeignKeyUnsupportedShape).
// These are the build's own refusals, which the build returns under its
// table lock before it gives any partition the foreign key. A desired-state
// run calls it for the whole plan before any statement runs, and a dry run
// calls it to learn them without running the build. It only reads the
// catalog, in one bounded read-only transaction on the pool, which must come
// from pkg/dbconn, and takes no table lock. The build's other checks of the
// server version, the parent's constraints, and the columns' attribute
// numbers on each partition are not part of it, so a caller does not claim
// them; the build reads them under its lock.
func AdmitPartitionedForeignKey(ctx context.Context, pool *pgxpool.Pool, sql string) error {
	st, spec, err := admitPartitionedFKShape(sql)
	if err != nil {
		return err
	}
	// The read carries the build's own description, which wraps the
	// refusal, so the caller reports the build's words.
	var (
		target indexTarget
		ref    fkReference
		tree   []partitionNode
	)
	err = briefTx{pool: pool}.read(ctx, "resolve the partitioned table and the referenced table", func(ctx context.Context, q querier) error {
		var versionNum int
		if err := q.QueryRow(ctx, `SELECT pg_catalog.current_setting('server_version_num')::pg_catalog.int4`).Scan(&versionNum); err != nil {
			return fmt.Errorf("read server_version_num: %w", err)
		}
		if err := spec.refuseDeleteSetColumns(serverMajorOf(versionNum)); err != nil {
			return err
		}
		var err error
		if target, err = resolveTarget(ctx, q, concurrentIndexBuild{tableSchema: st.Schema(), table: st.Table()}); err != nil {
			return err
		}
		if _, ref, err = resolveFKTarget(ctx, q, spec); err != nil {
			return err
		}
		tree, err = listPartitionTree(ctx, q, target.tableOID)
		return err
	})
	if err != nil {
		return err
	}
	// The build refuses the tree outside any read, as here, so the caller
	// reports its words for these refusals too.
	return refuseFKTree(target, ref, tree)
}
