package schemachange

import "fmt"

// RetainedSourceError is the retained source a resume-row-terminal refusal
// wraps when a done row's KeepOld rollback window is still open: the table
// a later run of the same table must wait for. A host builds its own remedy
// from it with errors.As instead of reading the refusal's text.
type RetainedSourceError struct {
	// Schema is the schema the retained source lives in.
	Schema string
	// Table is the name the retained source bears: OldName of the table.
	Table string
}

// Error implements the error interface.
func (e *RetainedSourceError) Error() string {
	return fmt.Sprintf("the retained source still stands as %s.%s", e.Schema, e.Table)
}
