package schemachange

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// ExtendedStatisticsTarget is one extended-statistics object's explicit
// ALTER STATISTICS … SET STATISTICS target. CREATE TABLE … LIKE INCLUDING
// ALL copies the object but leaves the copy at the server default, so the
// builder re-applies each explicit target; an object at the default is not
// recorded.
type ExtendedStatisticsTarget struct {
	// Schema is the statistics object's schema when it is not its table's,
	// and empty when it is, so two objects of one name in two schemas keep
	// their own targets.
	Schema string `json:"schema,omitempty"`
	// Name is the statistics object's unqualified name.
	Name string `json:"name"`
	// Target is the object's statistics target.
	Target int `json:"target"`
}

// readExtendedStatisticsTargets lists the table's extended-statistics
// objects whose target is set explicitly. The server stores the default as
// -1, or as NULL on servers whose catalog made the column nullable; both
// read as "default" and are left out. Objects sort by name, and an object
// in the table's own schema before a same-named one elsewhere.
func readExtendedStatisticsTargets(ctx context.Context, tx pgx.Tx, oid uint32) ([]ExtendedStatisticsTarget, error) {
	// INV: CO-9
	rows, err := tx.Query(ctx, `
		SELECT CASE WHEN s.stxnamespace OPERATOR(pg_catalog.=) c.relnamespace THEN ''
		            ELSE n.nspname::pg_catalog.text END,
		       s.stxname,
		       s.stxstattarget::int
		FROM pg_catalog.pg_statistic_ext s
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) s.stxrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) s.stxnamespace
		WHERE s.stxrelid OPERATOR(pg_catalog.=) $1 AND COALESCE(s.stxstattarget, -1) OPERATOR(pg_catalog.<>) -1
		ORDER BY s.stxname, 1`, oid)
	if err != nil {
		return nil, fmt.Errorf("read extended statistics targets: %w", err)
	}
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ExtendedStatisticsTarget, error) {
		var t ExtendedStatisticsTarget
		err := row.Scan(&t.Schema, &t.Name, &t.Target)
		return t, err
	})
	if err != nil {
		return nil, fmt.Errorf("read extended statistics targets: %w", err)
	}
	return targets, nil
}

// carryExtendedStatisticsTargets sets each explicit source target on the
// shadow object with the same definition. LIKE names the copies after the
// shadow, so the two sides are paired by definition, as cutover pairs them
// (D8). It runs on the shadow LIKE just made, where every source object
// has a copy; a source object without one is a catalog the builder does
// not understand, and it fails rather than leave the target behind.
func carryExtendedStatisticsTargets(ctx context.Context, tx pgx.Tx, schema string, sourceOID, shadowOID uint32, targets []ExtendedStatisticsTarget) error {
	if len(targets) == 0 {
		return nil
	}
	source, err := readStatistics(ctx, tx, sourceOID)
	if err != nil {
		return err
	}
	shadow, err := readStatistics(ctx, tx, shadowOID)
	if err != nil {
		return err
	}
	// A target names its object's schema only when it is not the table's,
	// so the pairs are keyed the same way.
	type sourceObject struct{ schema, name string }
	shadowFor := make(map[sourceObject]string, len(source))
	for _, pair := range pairByDefinition(DependentStatistics, source, shadow).Pairs {
		key := sourceObject{pair.Schema, pair.SourceName}
		if pair.Schema == schema {
			key.schema = ""
		}
		shadowFor[key] = pair.ShadowName
	}
	for _, t := range targets {
		name, paired := shadowFor[sourceObject{t.Schema, t.Name}]
		if !paired {
			return fmt.Errorf("source statistics object %s has no shadow counterpart to carry its target to", qualifiedTargetName(t))
		}
		sql := "ALTER STATISTICS " + pgx.Identifier{schema, name}.Sanitize() + " SET STATISTICS " + strconv.Itoa(t.Target)
		if _, err := tx.Exec(ctx, sql); err != nil {
			return fmt.Errorf("set statistics target of shadow statistics object %s for %s: %w", name, qualifiedTargetName(t), err)
		}
	}
	return nil
}

// qualifiedTargetName is the target's object name, schema-qualified when
// the object is not in its table's schema.
func qualifiedTargetName(t ExtendedStatisticsTarget) string {
	if t.Schema == "" {
		return t.Name
	}
	return t.Schema + "." + t.Name
}
