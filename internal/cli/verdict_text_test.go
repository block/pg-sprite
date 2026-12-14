package cli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/verdict"
)

// A verdict with no statement, such as a row security run with nothing to
// change, prints no statement line. One with a statement names it.
func TestVerdictTextPrintsAStatementLineOnlyForAStatement(t *testing.T) {
	var text strings.Builder
	require.NoError(t, writeVerdictText(&text, palette{}, verdict.Verdict{Outcome: verdict.OutcomeExecuted, Table: "public.documents"}))
	assert.Equal(t, "executed natively\n  table:     public.documents\n", text.String())

	text.Reset()
	require.NoError(t, writeVerdictText(&text, palette{}, verdict.Verdict{Outcome: verdict.OutcomeExecuted, Table: "public.documents", Statement: "ALTER TABLE documents ENABLE ROW LEVEL SECURITY"}))
	assert.Equal(t, "executed natively\n  table:     public.documents\n  statement: ALTER TABLE documents ENABLE ROW LEVEL SECURITY\n", text.String())
}

// A verdict for a statement whose comments were removed says so under the
// statement line.
func TestVerdictTextSaysCommentsWereRemoved(t *testing.T) {
	var text strings.Builder
	require.NoError(t, writeVerdictText(&text, palette{}, verdict.Verdict{
		Outcome:         verdict.OutcomeExecuted,
		Table:           "public.t",
		Statement:       "ALTER TABLE public.t ADD COLUMN note text",
		CommentsRemoved: true,
	}))
	assert.Equal(t, "executed natively\n  table:     public.t\n  statement: ALTER TABLE public.t ADD COLUMN note text\n"+
		"  comments:  the submitted statement's comments were removed before it was planned\n", text.String())
}
