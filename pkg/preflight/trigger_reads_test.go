package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A trigger function in a language other than PL/pgSQL is never read; it
// is reported unchecked with its language.
func TestReadTriggerFunctionNamesAnUncheckedLanguage(t *testing.T) {
	reads := readTriggerFunction(triggerFunction{language: "plpython3u"})
	assert.Empty(t, reads.Columns)
	assert.Equal(t, "is written in plpython3u", reads.Unchecked)
}

// A PL/pgSQL definition that does not parse is reported unchecked, never
// clean, and names the parser's error so an operator can see why.
func TestReadTriggerFunctionNamesTheParseErrorOfAnUnparsedBody(t *testing.T) {
	definition := "CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW END $$"
	reads := readTriggerFunction(triggerFunction{language: "plpgsql", definition: &definition})
	assert.Empty(t, reads.Columns)
	assert.Equal(t, "could not be parsed (parse the trigger function: syntax error at end of input)", reads.Unchecked)
}

func TestLinesPhrase(t *testing.T) {
	assert.Empty(t, linesPhrase(nil))
	assert.Equal(t, "line 4", linesPhrase([]int{4}))
	assert.Equal(t, "lines 3 and 7", linesPhrase([]int{3, 7}))
	assert.Equal(t, "lines 3, 5 and 7", linesPhrase([]int{3, 5, 7}))
}
