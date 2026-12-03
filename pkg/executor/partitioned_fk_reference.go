package executor

import (
	"context"
	"fmt"
)

// referencedPrimaryKeySQL lists the columns of table $1's primary key in key
// order, each with its attribute number: the referenced columns PostgreSQL
// takes for a foreign key that names none. Every relation, function,
// operator, and cast is pg_catalog-qualified (CO-9).
const referencedPrimaryKeySQL = `SELECT a.attname, a.attnum
		   FROM pg_catalog.pg_constraint c
		  CROSS JOIN LATERAL pg_catalog.unnest(c.conkey) WITH ORDINALITY AS k(attnum, ord)
		   JOIN pg_catalog.pg_attribute a
		     ON a.attrelid OPERATOR(pg_catalog.=) c.conrelid
		    AND a.attnum OPERATOR(pg_catalog.=) k.attnum
		  WHERE c.conrelid OPERATOR(pg_catalog.=) $1
		    AND c.contype::pg_catalog.text OPERATOR(pg_catalog.=) 'p'
		  ORDER BY k.ord`

// resolveFKTarget resolves the referenced table the way resolveFKReference
// does and returns the spec every step renders. A foreign key that names no
// referenced columns references the table's primary key, as PostgreSQL's own
// ADD FOREIGN KEY does, so its columns are read here and written into the
// spec: every leaf's statement and the parent's then name them, and the
// leaf step's spec is never without them. A referenced table without a
// primary key, or whose primary key has another number of columns than the
// foreign key, is refused with ErrPartitionedForeignKeyUnsupportedShape,
// which PostgreSQL refuses too.
func resolveFKTarget(ctx context.Context, q querier, spec partitionedFKSpec) (partitionedFKSpec, fkReference, error) {
	ref, err := resolveFKReference(ctx, q, spec)
	if err != nil {
		return partitionedFKSpec{}, fkReference{}, err
	}
	if len(spec.refColumns) > 0 {
		return spec, ref, nil
	}
	name := qualifiedName(ref.schema, ref.table)
	rows, err := q.Query(ctx, referencedPrimaryKeySQL, ref.oid)
	if err != nil {
		return partitionedFKSpec{}, fkReference{}, fmt.Errorf("read the primary key of %s: %w", name, err)
	}
	defer rows.Close()
	var (
		columns []string
		attnums []int16
	)
	for rows.Next() {
		var (
			column string
			attnum int16
		)
		if err := rows.Scan(&column, &attnum); err != nil {
			return partitionedFKSpec{}, fkReference{}, fmt.Errorf("scan the primary key of %s: %w", name, err)
		}
		columns = append(columns, column)
		attnums = append(attnums, attnum)
	}
	if err := rows.Err(); err != nil {
		return partitionedFKSpec{}, fkReference{}, fmt.Errorf("read the primary key of %s: %w", name, err)
	}
	if len(columns) == 0 {
		return partitionedFKSpec{}, fkReference{}, fmt.Errorf("%w: foreign key %s names no referenced columns and %s has no primary key; name the referenced columns",
			ErrPartitionedForeignKeyUnsupportedShape, spec.name, name)
	}
	if len(columns) != len(spec.columns) {
		return partitionedFKSpec{}, fkReference{}, fmt.Errorf("%w: foreign key %s has %d columns referencing the %d columns of the primary key of %s",
			ErrPartitionedForeignKeyUnsupportedShape, spec.name, len(spec.columns), len(columns), name)
	}
	spec.refColumns, ref.attnums = columns, attnums
	return spec, ref, nil
}
