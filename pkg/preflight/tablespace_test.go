package preflight

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// PostgreSQL skips the CREATE check for the database's default tablespace,
// so the role may name it without the grant; any other tablespace needs
// CREATE.
func TestJudgeTablespaceUse(t *testing.T) {
	cases := []struct {
		name            string
		databaseDefault bool
		mayCreate       bool
		want            TablespaceUse
	}{
		{"the database's default needs no grant", true, false, TablespaceUsable},
		{"a granted tablespace is usable", false, true, TablespaceUsable},
		{"an ungranted tablespace is denied", false, false, TablespaceCreateDenied},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, judgeTablespaceUse(c.databaseDefault, c.mayCreate), c.name)
	}
}
