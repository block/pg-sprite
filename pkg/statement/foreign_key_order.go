package statement

import (
	"errors"
	"fmt"
	"strings"
)

// ErrForeignKeyCycle is returned when the foreign keys among tables one
// change creates form a cycle, so no order creates each table after every
// table it references. A table that references itself is not a cycle.
var ErrForeignKeyCycle = errors.New("foreign keys among the tables the change creates form a cycle")

// ErrDuplicateNewTable is returned when two desired files of one change
// declare the same table.
var ErrDuplicateNewTable = errors.New("two desired files of the change declare the same table")

// ForeignKeyCycleError names the tables of a foreign key cycle in reference
// order: each table references the next, and the last references the first.
type ForeignKeyCycleError struct {
	Tables []string
}

func (e *ForeignKeyCycleError) Error() string {
	steps := make([]string, len(e.Tables))
	for i, table := range e.Tables {
		steps[i] = table + " references " + e.Tables[(i+1)%len(e.Tables)]
	}
	last := len(steps) - 1
	if last > 0 {
		steps[last] = "and " + steps[last]
	}
	sep := ", "
	if len(steps) == 2 {
		sep = " "
	}
	return fmt.Sprintf("%v: %s", ErrForeignKeyCycle, strings.Join(steps, sep))
}

func (e *ForeignKeyCycleError) Unwrap() error { return ErrForeignKeyCycle }

// ForeignKeyOrder returns tables in an order that creates each one after
// every other listed table its foreign keys reference. Tables with no such
// dependency between them keep their order in tables. A reference to a
// table not listed is ignored, since such a table already exists or is
// none of the change's. It fails with a *ForeignKeyCycleError when the
// references among the listed tables form a cycle, and with
// ErrDuplicateNewTable when two entries declare the same table.
func ForeignKeyOrder(tables []DesiredSchema) ([]DesiredSchema, error) {
	return foreignKeyOrder(tables, DesiredSchema.ReferencedTables)
}

// ForeignKeyOrderIn is ForeignKeyOrder for tables that are all created in
// schema: a foreign key that names schema itself, as REFERENCES
// schema.table, orders its table as an unqualified reference does.
func ForeignKeyOrderIn(schema string, tables []DesiredSchema) ([]DesiredSchema, error) {
	return foreignKeyOrder(tables, func(ds DesiredSchema) []string { return ds.ReferencedTablesIn(schema) })
}

func foreignKeyOrder(tables []DesiredSchema, references func(DesiredSchema) []string) ([]DesiredSchema, error) {
	byName := make(map[string]DesiredSchema, len(tables))
	for _, ds := range tables {
		if _, dup := byName[ds.Table()]; dup {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateNewTable, ds.Table())
		}
		byName[ds.Table()] = ds
	}
	const (
		unvisited = iota
		visiting
		done
	)
	state := make(map[string]int, len(tables))
	var stack []string
	ordered := make([]DesiredSchema, 0, len(tables))
	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case done:
			return nil
		case visiting:
			start := 0
			for i, on := range stack {
				if on == name {
					start = i
				}
			}
			return &ForeignKeyCycleError{Tables: append([]string(nil), stack[start:]...)}
		}
		state[name] = visiting
		stack = append(stack, name)
		for _, ref := range references(byName[name]) {
			if _, listed := byName[ref]; !listed {
				continue
			}
			if err := visit(ref); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = done
		ordered = append(ordered, byName[name])
		return nil
	}
	for _, ds := range tables {
		if err := visit(ds.Table()); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

// ReferencedNewTables returns the tables in newTables that desired's
// foreign keys reach, directly or through another of them, in the order
// ForeignKeyOrder gives, so each can be created before the tables that
// reference it. newTables is every table the change creates; an entry for
// desired's own table is skipped, so a caller can pass the same list for
// each file it plans. It fails with a *ForeignKeyCycleError when the tables
// reached form a cycle, including one back to desired's table.
func ReferencedNewTables(desired DesiredSchema, newTables []DesiredSchema) ([]DesiredSchema, error) {
	byName := make(map[string]DesiredSchema, len(newTables))
	for _, ds := range newTables {
		if ds.Table() == desired.Table() {
			continue
		}
		if _, dup := byName[ds.Table()]; dup {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateNewTable, ds.Table())
		}
		byName[ds.Table()] = ds
	}
	if len(byName) == 0 {
		return nil, nil
	}
	reached := map[string]bool{}
	var closure []DesiredSchema
	queue := desired.ReferencedTables()
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		ds, listed := byName[name]
		if !listed || reached[name] {
			continue
		}
		reached[name] = true
		closure = append(closure, ds)
		queue = append(queue, ds.ReferencedTables()...)
	}
	if len(closure) == 0 {
		return nil, nil
	}
	ordered, err := ForeignKeyOrder(append(closure, desired))
	if err != nil {
		return nil, err
	}
	return ordered[:len(ordered)-1], nil
}
