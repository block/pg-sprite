package schemachange

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// partitionFidelity is what a partition of a tree carries that CREATE
// TABLE ... PARTITION OF does not give its shadow partition, and that the
// shadow-partition-local refusal admits: its replica identity, DEFAULT or
// FULL, its table comment, and its effective table grants. Its shadow
// partition is created under the owner's default privileges, which may
// grant more or less than the partition does, so the grants are reset to
// the source partition's; column grants are not carried, and the build
// refuses a partition whose column grants differ from its shadow's. The
// gated statement runs on the shadow root and changes none of these on a
// partition, so a source partition and its shadow agree on them at every
// point after the build.
type partitionFidelity struct {
	replicaIdentity string
	comment         string
	grants          []Grant
}

// readPartitionFidelity reads the partition fidelity of the relation oid.
func readPartitionFidelity(ctx context.Context, tx pgx.Tx, oid uint32) (partitionFidelity, error) {
	var f partitionFidelity
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	err := tx.QueryRow(ctx, `
		SELECT c.relreplident::pg_catalog.text, COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'), '')
		  FROM pg_catalog.pg_class c
		 WHERE c.oid OPERATOR(pg_catalog.=) $1`, oid).Scan(&f.replicaIdentity, &f.comment)
	if err != nil {
		return partitionFidelity{}, fmt.Errorf("read partition metadata: %w", err)
	}
	if f.grants, err = readGrants(ctx, tx, oid); err != nil {
		return partitionFidelity{}, err
	}
	return f, nil
}

// drift names the facts of f that differ from want.
func (f partitionFidelity) drift(want partitionFidelity) []string {
	var drifted []string
	if f.replicaIdentity != want.replicaIdentity {
		drifted = append(drifted, "replica_identity")
	}
	if f.comment != want.comment {
		drifted = append(drifted, "comment")
	}
	if !slices.Equal(f.grants, want.grants) {
		drifted = append(drifted, "grants")
	}
	return drifted
}

// mirrorPartitionFidelity gives every shadow partition of tree, at every
// depth, the partition fidelity of its source partition, inside the
// build's transaction and under the owner's role the build set.
func mirrorPartitionFidelity(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	for _, p := range tree.partitions {
		want, err := readPartitionFidelity(ctx, tx, p.sourceOID)
		if err != nil {
			return fmt.Errorf("partition %s.%s: %w", tree.schema, p.source, err)
		}
		table := pgx.Identifier{tree.schema, p.shadow}.Sanitize()
		if err := applyReplicaIdentity(ctx, tx, table, want.replicaIdentity); err != nil {
			return err
		}
		if want.comment != "" {
			sql, err := formatSQL(ctx, tx, "COMMENT ON TABLE %s IS %L", table, want.comment)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, sql); err != nil {
				return fmt.Errorf("set shadow partition %s.%s comment: %w", tree.schema, p.shadow, err)
			}
		}
		if err := syncGrants(ctx, tx, table, p.shadowOID, want.grants); err != nil {
			return err
		}
	}
	return nil
}

// confirmPartitionFidelity refuses, cutover-fidelity-drift, a tree any
// partition of which no longer agrees with its shadow partition on its
// partition fidelity, naming each pair and the facts that differ. Both
// sides are read live: the gated statement changes neither, so a
// difference is a change one of them took since the build, such as a
// grant or a comment on the source partition the swap would lose.
func confirmPartitionFidelity(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	var drift []string
	for _, p := range tree.partitions {
		source, err := readPartitionFidelity(ctx, tx, p.sourceOID)
		if err != nil {
			return fmt.Errorf("partition %s.%s: %w", tree.schema, p.source, err)
		}
		shadow, err := readPartitionFidelity(ctx, tx, p.shadowOID)
		if err != nil {
			return fmt.Errorf("shadow partition %s.%s: %w", tree.schema, p.shadow, err)
		}
		if drifted := shadow.drift(source); len(drifted) > 0 {
			drift = append(drift, fmt.Sprintf("%s.%s differs from %s.%s on %s", tree.schema, p.shadow, tree.schema, p.source, strings.Join(drifted, ", ")))
		}
	}
	if len(drift) == 0 {
		return nil
	}
	// INV: ST-5
	return refuse(CauseFidelityDrift, nil, "shadow partitions of %s.%s no longer mirror their source partitions: %s", tree.schema, tree.root, strings.Join(drift, "; "))
}
