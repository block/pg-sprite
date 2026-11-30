package cli

import (
	"fmt"

	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/plan"
)

// copySwapRunFlags is the copy-and-swap policy an --alter dry run took from
// its command line: the flags the run with the same command line would run
// the route under, which the dry run's preflight checked.
type copySwapRunFlags struct {
	blockWrites    string
	freeDisk       int64
	slotLagCeiling int64
	keepOld        bool
	restart        string
}

// copySwapFlags is the copy-and-swap policy this command's flags give
// the run.
func (c *MigrateCmd) copySwapFlags() copySwapRunFlags {
	return copySwapRunFlags{
		blockWrites:    c.BlockWrites,
		freeDisk:       int64(c.FreeDisk),
		slotLagCeiling: int64(c.SlotLagCeiling),
		keepOld:        c.KeepOld,
		restart:        c.Restart,
	}
}

// writeCopySwapRunFlags names, for a plan that runs a statement through
// copy-and-swap, how the run would run it under the flags the dry run took:
// live or offline, the free disk declared, what becomes of the old table,
// and whether an earlier run's leftover is discarded first. The plan
// reaches the text only when the route's preflight passed under these
// flags. The preflight asks the free disk for what this run still needs: a
// fresh run's whole shadow, a resumed run's growth, and nothing for a run
// that only finishes a committed swap, so the text claims no more than
// that the declared space covers it.
func writeCopySwapRunFlags(w *stickyWriter, report plan.Report, flags copySwapRunFlags) {
	table := report.Schema + "." + report.Table
	w.entry("copy-and-swap:")
	lines := []string{}
	if flags.blockWrites != "" {
		lines = append(lines, fmt.Sprintf("offline (--block-writes): every write to %s fails with SQLSTATE 55006 from the moment the run fences it until the swap, "+
			"and the run needs no logical decoding", table))
		lines = append(lines, fmt.Sprintf("free disk (--free-disk): %s declared, which the preflight found covers the space this run still needs",
			formatBytes(uint64(flags.freeDisk))))
	} else {
		ceiling, source := flags.slotLagCeiling, "--slot-lag-ceiling"
		if ceiling == 0 {
			ceiling, source = decode.DefaultSlotLagCeiling, "the --slot-lag-ceiling default"
		}
		lines = append(lines, fmt.Sprintf("live: writes to %s keep flowing and stream through a replication slot, "+
			"and a run that streams stops once the slot holds more than %s of WAL (%s)", table, formatBytes(uint64(ceiling)), source))
		lines = append(lines, fmt.Sprintf("free disk (--free-disk): %s declared, which the preflight found covers the space this run still needs, that ceiling included",
			formatBytes(uint64(flags.freeDisk))))
	}
	if flags.keepOld {
		lines = append(lines, "the old table is kept under its _old name after the swap, for you to drop (--keep-old)")
	} else {
		lines = append(lines, "the old table is dropped before the run reports done")
	}
	if flags.restart != "" {
		lines = append(lines, fmt.Sprintf("an earlier run's leftover on %s, if one stands, is discarded before the run starts over (--restart)", table))
	}
	for _, line := range lines {
		for i, wrapped := range wrapWords(line, dryRunTextWidth-4) {
			lead := "  - "
			if i > 0 {
				lead = "    "
			}
			w.printf("%s%s\n", lead, wrapped)
		}
	}
}
