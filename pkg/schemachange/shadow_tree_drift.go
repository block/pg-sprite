package schemachange

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// checkShadowTreeDrift reads, in tx, the partitions under the shadow root
// and refuses, CausePartitionTreeDrift, when they no longer pair with the
// source partitions as the build paired them (P5). A partition attached to
// the shadow root or created under it holds rows no leaf proof covers,
// which the swap would bring live; a shadow partition detached, renamed,
// moved, or dropped and created again is not the relation its leaf proof
// verified, and the rename plan would name it. So the shadow side is
// paired again with the source partitions the build recorded, and each
// pair's shadow partition must still be the relation the build created.
func checkShadowTreeDrift(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	// INV: ST-6
	shadows, err := readTreeAsBuilt(ctx, tx, tree.schema, tree.shadowRootOID)
	if err != nil {
		return err
	}
	now := shadowTree{schema: tree.schema}
	drift := now.pair(tree.sourcePartitions(), shadows)
	drift = append(drift, replacedShadowPartitions(tree, now)...)
	if len(drift) == 0 {
		return nil
	}
	return refuse(CausePartitionTreeDrift, nil, "the shadow tree of %s.%s changed since it was built: %s; "+
		"run the schema change again with --restart, which builds a new shadow tree",
		tree.schema, tree.root, strings.Join(drift, "; "))
}

// replacedShadowPartitions names each shadow partition now paired by name
// that is another relation than the one the build paired with the same
// source partition.
func replacedShadowPartitions(built, now shadowTree) []string {
	builtShadow := make(map[uint32]uint32, len(built.partitions))
	for _, p := range built.partitions {
		builtShadow[p.sourceOID] = p.shadowOID
	}
	var replaced []string
	for _, p := range now.partitions {
		if was := builtShadow[p.sourceOID]; was != p.shadowOID {
			replaced = append(replaced, fmt.Sprintf("shadow partition %s.%s is relation %d, the build created %d", built.schema, p.shadow, p.shadowOID, was))
		}
	}
	return replaced
}
