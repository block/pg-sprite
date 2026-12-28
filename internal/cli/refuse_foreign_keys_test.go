package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/verdict"
)

// A row-security file that declares a foreign key is refused whole under
// --refuse-foreign-keys, before pg-sprite connects: the row-security door
// does not tell a new key from one the live table already has.
func TestDiffRefusesARowSecurityFileWithAForeignKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "documents.sql")
	require.NoError(t, os.WriteFile(file, []byte(`CREATE TABLE documents (
    id bigint PRIMARY KEY,
    owner_id bigint REFERENCES owners (id)
);
ALTER TABLE documents ENABLE ROW LEVEL SECURITY;`), 0o600))
	cmd := &DiffCmd{Desired: file, JSON: true, RefuseForeignKeys: true}
	var out strings.Builder
	err := cmd.run(t.Context(), &out)
	require.ErrorIs(t, err, verdict.ErrRefused)
	var v verdict.Verdict
	require.NoError(t, json.Unmarshal([]byte(out.String()), &v))
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonForeignKeyRefused, v.Reason)
	assert.Equal(t, verdict.ClassProjectRule, v.Class)
	assert.Empty(t, v.Owner)
	assert.Contains(t, v.Detail, "Remove the foreign key from the file")
}

// --alter runs the reviewed statement as written, so a run that refuses
// foreign keys cannot take it: the usage error says which flag to drop.
func TestMigrateRefuseForeignKeysCannotCombineWithAlter(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Main([]string{
		"migrate", "--json",
		"--url", "postgres://user@127.0.0.1:1/app",
		"--alter", "ALTER TABLE public.orders ADD COLUMN note text",
		"--refuse-foreign-keys",
	}, "test", &stdout, &stderr)
	assert.Equal(t, exitFailed, code)
	assert.Empty(t, stdout.String())
	assert.Contains(t, stderr.String(), "--refuse-foreign-keys cannot be combined with --alter")
}
