package statement

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TriggerRowReads names the columns a trigger function's body reads of the
// row, with the body lines PostgreSQL would name in an error, for the
// shapes common frameworks generate, and reports a body it cannot check
// rather than guessing at it.
func TestTriggerRowReads(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		columns   map[string][]int
		unchecked string
	}{
		{
			name: "a record assigned NEW and written through, as Hasura's updated_at trigger does",
			body: `
DECLARE
  _new record;
BEGIN
  _new := NEW;
  _new."updated_at" = NOW();
  RETURN _new;
END;
`,
			columns: map[string][]int{"updated_at": {6}},
		},
		{
			name: "whole rows compared and a field read and assigned, as Diesel's updated_at trigger does",
			body: `
BEGIN
    IF (
        NEW IS DISTINCT FROM OLD AND
        NEW.updated_at IS NOT DISTINCT FROM OLD.updated_at
    ) THEN
        NEW.updated_at := current_timestamp;
    END IF;
    RETURN NEW;
END;
`,
			columns: map[string][]int{"updated_at": {3, 7}},
		},
		{
			name: "fields read on several lines, one quoted",
			body: `
BEGIN
  NEW."Total" = NEW.qty * NEW.price;
  IF OLD.status <> NEW.status THEN
    INSERT INTO audit (id, status) VALUES (NEW.id, NEW.status);
  END IF;
  RETURN NEW;
END;
`,
			columns: map[string][]int{"Total": {3}, "qty": {3}, "price": {3}, "status": {4, 5}, "id": {5}},
		},
		{
			name: "a column named only in a comment, a string literal, and a local variable",
			body: `
DECLARE
  blob text;
BEGIN
  -- NEW.blob is gone
  blob := 'NEW.blob';
  RAISE NOTICE 'OLD.blob %', blob;
  RETURN NEW;
END;
`,
			columns: map[string][]int{},
		},
		{
			name: "dynamic SQL",
			body: `
BEGIN
  EXECUTE format('UPDATE counts SET n = n + 1 WHERE kind = %L', TG_ARGV[0]);
  RETURN NEW;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedDynamicSQL,
		},
		{
			name: "a whole row passed to a function",
			body: `
BEGIN
  PERFORM pg_notify('rows', to_jsonb(NEW) ->> 'blob');
  RETURN NEW;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedWholeRow,
		},
		{
			name: "a whole row expanded into another table",
			body: `
BEGIN
  INSERT INTO audit SELECT OLD.*;
  RETURN OLD;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedWholeRow,
		},
		{
			name: "dynamic SQL and a whole row, beside a field",
			body: `
BEGIN
  EXECUTE 'SELECT $1' USING NEW;
  NEW.seen := true;
  RETURN NEW;
END;
`,
			columns:   map[string][]int{"seen": {4}},
			unchecked: UncheckedDynamicSQL + " and " + UncheckedWholeRow,
		},
		{
			name: "an alias of NEW passed whole and read through",
			body: `
DECLARE
  r ALIAS FOR NEW;
BEGIN
  PERFORM pg_notify('c', to_jsonb(r)::text);
  RETURN r;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedWholeRow,
		},
		{
			name: "a quoted alias of OLD whose field is read",
			body: `
DECLARE
  "Prev" alias for old;
BEGIN
  IF "Prev".status = 'closed' THEN
    RETURN NULL;
  END IF;
  RETURN NEW;
END;
`,
			columns: map[string][]int{"status": {5}},
		},
		{
			name: "a record declared with NEW and read",
			body: `
DECLARE
  _new record := NEW;
BEGIN
  IF _new.status = 'x' THEN
    RETURN NULL;
  END IF;
  RETURN NEW;
END;
`,
			columns: map[string][]int{"status": {5}},
		},
		{
			name: "a record declared with DEFAULT OLD and passed whole",
			body: `
DECLARE
  prev record DEFAULT OLD;
BEGIN
  PERFORM pg_notify('c', row_to_json(prev)::text);
  RETURN NEW;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedWholeRow,
		},
		{
			name: "NEW assigned to a variable that is not a record",
			body: `
DECLARE
  r orders%ROWTYPE;
BEGIN
  r := NEW;
  PERFORM pg_notify('c', r.status);
  RETURN NEW;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedWholeRow,
		},
		{
			name: "a variable that is not a record declared with NEW",
			body: `
DECLARE
  r orders%ROWTYPE := NEW;
BEGIN
  PERFORM pg_notify('c', r.status);
  RETURN NEW;
END;
`,
			columns:   map[string][]int{},
			unchecked: UncheckedWholeRow,
		},
		{
			name: "rows compared into a flag, and OLD assigned to NEW",
			body: `
DECLARE
  same boolean;
BEGIN
  same := OLD = NEW;
  IF same THEN
    NEW := OLD;
  END IF;
  RETURN NEW;
END;
`,
			columns: map[string][]int{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, err := TriggerRowReads("CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$" + tc.body + "$$")
			require.NoError(t, err)
			assert.Equal(t, tc.columns, reads.Columns)
			assert.Equal(t, tc.unchecked, reads.Unchecked)
		})
	}
}
