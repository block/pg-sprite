package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/verdict"
)

// A reviewed table drop takes its acknowledgements on the request, bound
// to the pin, so a policy carrying any acknowledgement is rejected with
// that acknowledgement's own sentinel before any database work: the nil
// pool proves nothing was read.
func TestRunDropTableRejectsAcknowledgementsInTheOptions(t *testing.T) {
	req := DropTableRequest{Schema: "public", Table: "old_widgets"}
	for _, a := range ackKinds() {
		opts := withAck(t, DefaultOptions(), a, "public.old_widgets")
		v, err := RunDropTable(t.Context(), nil, req, opts)
		require.ErrorIs(t, err, a.desiredErr(), "acknowledgement %q", a)
		assert.Equal(t, verdict.Verdict{}, v)
	}
}
