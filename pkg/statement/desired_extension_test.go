package statement

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file holding one CREATE EXTENSION is admitted through the extension
// front door, IF NOT EXISTS included: for an extension it declares what the
// plain form does. The file names no schema or version, so both are left
// to the server, and the canonical statement keeps IF NOT EXISTS as written.
func TestParseDesiredFileAdmitsAnExtensionFile(t *testing.T) {
	file, err := ParseDesiredFile("-- gen_random_uuid() and digest()\nCREATE EXTENSION IF NOT EXISTS pgcrypto;\n")
	require.NoError(t, err)

	extension, ok := file.Extension()
	require.True(t, ok)
	_, isSchema := file.Schema()
	_, isEnum := file.EnumType()
	assert.False(t, isSchema)
	assert.False(t, isEnum)
	assert.Empty(t, file.Table())
	assert.Equal(t, "pgcrypto", extension.Name())
	assert.Equal(t, ExtensionSpec{Name: "pgcrypto"}, extension.Spec())
	want := []string{"CREATE EXTENSION IF NOT EXISTS pgcrypto"}
	assert.Equal(t, want, statementSQL(extension.Statements()))
	assert.Equal(t, want, statementSQL(file.Statements()))
}

// SCHEMA and VERSION are part of what the file declares: a plan compares
// them against the live extension.
func TestParseDesiredFileReadsAnExtensionsSchemaAndVersion(t *testing.T) {
	file, err := ParseDesiredFile("CREATE EXTENSION citext SCHEMA extensions VERSION '1.6';")
	require.NoError(t, err)
	extension, ok := file.Extension()
	require.True(t, ok)
	assert.Equal(t, ExtensionSpec{Name: "citext", Schema: "extensions", Version: "1.6"}, extension.Spec())
	assert.Equal(t, []string{"CREATE EXTENSION citext SCHEMA extensions VERSION \"1.6\""}, statementSQL(file.Statements()))
}

// CASCADE would install every extension the declared one requires without
// the file declaring them, so the extension door refuses it rather than
// create what no file names; an option given twice is refused as the server
// refuses it.
func TestParseDesiredFileRefusesAnExtensionOptionItDoesNotRun(t *testing.T) {
	_, err := ParseDesiredFile("CREATE EXTENSION earthdistance CASCADE;")
	require.ErrorIs(t, err, ErrExtensionOption)

	_, err = ParseDesiredFile("CREATE EXTENSION pgcrypto SCHEMA a SCHEMA b;")
	require.ErrorIs(t, err, ErrExtensionOption)
}

// An extension file holds its CREATE EXTENSION and nothing else. A
// statement another desired file holds is refused as belonging in a file of
// its own; any other is refused as a table file refuses it. A file that
// also declares a table stays a table file, which refuses the extension.
func TestParseDesiredFileRefusesAnExtensionFileThatHoldsMore(t *testing.T) {
	_, err := ParseDesiredFile("CREATE EXTENSION pgcrypto; CREATE EXTENSION citext")
	var fileErr *ExtensionFileError
	require.ErrorAs(t, err, &fileErr)
	assert.Equal(t, "CREATE EXTENSION citext", fileErr.SQL)
	assert.Equal(t, DeclaredExtension, fileErr.Object)
	require.ErrorIs(t, err, ErrExtensionAlone)

	_, err = ParseDesiredFile("CREATE EXTENSION pgcrypto; CREATE INDEX ON t (x)")
	require.ErrorIs(t, err, ErrExtensionAlone)

	_, err = ParseDesiredFile("CREATE EXTENSION pgcrypto; CREATE VIEW v AS SELECT 1")
	var disallowed *DisallowedStatementError
	require.ErrorAs(t, err, &disallowed)
	assert.False(t, errors.Is(err, ErrExtensionAlone))

	file, err := ParseDesiredFile("CREATE TABLE t (id bigint PRIMARY KEY); CREATE EXTENSION pgcrypto")
	require.Error(t, err)
	_, ok := file.Extension()
	assert.False(t, ok)
}

// An enum type file that also holds an extension sends the extension to a
// file of its own.
func TestParseDesiredFileRefusesAnExtensionInAnEnumTypeFile(t *testing.T) {
	_, err := ParseDesiredFile("CREATE TYPE mood AS ENUM ('happy'); CREATE EXTENSION pgcrypto")
	var fileErr *EnumTypeFileError
	require.ErrorAs(t, err, &fileErr)
	assert.Equal(t, DeclaredExtension, fileErr.Object)
}
