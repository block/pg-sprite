package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/block/pg-sprite/pkg/capabilities"
)

type capabilitiesResponse struct {
	Version      string             `json:"version"`
	Capabilities []capabilities.Row `json:"capabilities"`
}

func (c *CapabilitiesCmd) run(out io.Writer) error {
	rows, err := capabilities.Rows()
	if err != nil {
		return fmt.Errorf("load capabilities: %w", err)
	}
	if c.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(capabilitiesResponse{Version: c.binaryVersion(), Capabilities: rows}); err != nil {
			return fmt.Errorf("write capabilities JSON: %w", err)
		}
		return nil
	}
	return writeCapabilitiesText(out, c.palette(out), rows)
}

// writeCapabilitiesText renders the matrix one block per operation, grouped
// under an area label: the full operation name wrapped at dryRunTextWidth
// and indented two spaces, then its attributes indented four, a blank line
// between blocks so a wrapped name never reads as the next one. Nothing is
// truncated, so rows whose names share a long prefix stay distinguishable
// in any terminal width and when piped. Display only — the JSON is the
// contract.
func writeCapabilitiesText(out io.Writer, pal palette, rows []capabilities.Row) error {
	var b strings.Builder
	var area capabilities.Area
	for _, row := range rows {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		if row.Area != area {
			area = row.Area
			b.WriteString(pal.bold(string(area)+":") + "\n")
		}
		writeCapabilityBlock(&b, row)
	}
	if _, err := io.WriteString(out, b.String()); err != nil {
		return fmt.Errorf("write capabilities: %w", err)
	}
	return nil
}

// copyAndSwapOptIn is the command and flag that open the copy-and-swap
// route for one run; a library caller sets CopySwapOptions.Enabled instead.
const copyAndSwapOptIn = "migrate --copy-and-swap"

// optIn names the command and flag a run must pass before the row's
// operation runs, or "" when the row needs none. A preview row runs only
// when the run opens its route, and the copy-and-swap route is the opt-in
// one.
func optIn(row capabilities.Row) string {
	if row.Maturity == capabilities.MaturityPreview && row.EnginePath == capabilities.PathCopyAndSwap {
		return copyAndSwapOptIn
	}
	return ""
}

// writeCapabilityBlock writes one operation: its name, a line of the
// row's mark, tier, maturity (supported rows only), backend, and front-door
// admission, then the command and flag a preview row needs, the oldest
// server major a row runs on when that is later than the oldest supported
// one, and the owning tool class, each only when the row carries one.
func writeCapabilityBlock(b *strings.Builder, row capabilities.Row) {
	for _, line := range wrapWords(row.Operation, dryRunTextWidth-2) {
		b.WriteString("  " + line + "\n")
	}
	attrs := []string{string(row.StatusMark) + " " + string(row.Tier)}
	if row.Maturity != "" {
		attrs = append(attrs, string(row.Maturity))
	}
	attrs = append(attrs, string(row.EnginePath),
		"migrate: "+doorLabel(row.FrontDoors.Migrate),
		"diff: "+doorLabel(row.FrontDoors.Diff))
	b.WriteString("    " + strings.Join(attrs, " · ") + "\n")
	if opt := optIn(row); opt != "" {
		b.WriteString("    preview: runs only with " + opt + "\n")
	}
	if row.MinServerMajor != 0 {
		fmt.Fprintf(b, "    needs PostgreSQL %d or later\n", row.MinServerMajor)
	}
	if row.OwningToolClass != "" {
		const label = "owner: "
		indent := strings.Repeat(" ", 4+len(label))
		for j, line := range wrapWords(row.OwningToolClass, dryRunTextWidth-len(indent)) {
			if j == 0 {
				b.WriteString("    " + label + line + "\n")
				continue
			}
			b.WriteString(indent + line + "\n")
		}
	}
}

func doorLabel(status capabilities.FrontDoorStatus) string {
	switch status {
	case capabilities.DoorSupported:
		return "yes"
	case capabilities.DoorRefused:
		return "ref"
	case capabilities.DoorNotApplicable:
		return "n/a"
	}
	return string(status)
}
