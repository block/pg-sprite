package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Every typed acknowledgement is refused for the online create of a
// partition: none of them names a blocking form, a copy-and-swap run, or a
// discard it has.
func TestCreatePartitionRefusesEveryAcknowledgement(t *testing.T) {
	cases := map[string]func(*Options){
		"force":             func(o *Options) { o.Force = "app.events_2028" },
		"accept-blocking":   func(o *Options) { o.AcceptBlocking = "app.events" },
		"allow-destructive": func(o *Options) { o.AllowDestructive = "app.events" },
		"restart":           func(o *Options) { o.CopySwap.Restart = "app.events_2028" },
		"block-writes":      func(o *Options) { o.CopySwap.BlockWrites = "app.events_2028" },
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			var opts Options
			set(&opts)
			require.ErrorIs(t, rejectCreatePartitionAcks(opts), ErrCreatePartitionAcknowledgement)
		})
	}
	require.NoError(t, rejectCreatePartitionAcks(Options{}))
}
