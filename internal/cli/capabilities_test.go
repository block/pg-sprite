package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/capabilities"
)

func TestCapabilitiesJSON(t *testing.T) {
	cmd := CapabilitiesCmd{JSON: true, version: "test-version"}
	var out bytes.Buffer
	require.NoError(t, cmd.run(&out))

	var response capabilitiesResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	rows, err := capabilities.Rows()
	require.NoError(t, err)
	assert.NotEmpty(t, response.Version)
	assert.Equal(t, cmd.binaryVersion(), response.Version)
	assert.Len(t, response.Capabilities, len(rows))

	var tierTwo, diffRefused, toolOwned int
	for _, row := range response.Capabilities {
		if row.Tier == capabilities.TierTwo {
			tierTwo++
		}
		if row.FrontDoors.Diff == capabilities.DoorRefused {
			diffRefused++
		}
		if row.OwningToolClass != "" {
			toolOwned++
		}
	}
	assert.Positive(t, tierTwo)
	assert.Positive(t, diffRefused)
	assert.Positive(t, toolOwned)
}

// The jq recipes in docs/capabilities.md select on the JSON keys maturity and
// min_server_major, so their spelling is pinned on the raw output rather than
// through the Row type, which would round-trip a renamed tag unnoticed.
func TestCapabilitiesJSONMaturityKeys(t *testing.T) {
	cmd := CapabilitiesCmd{JSON: true, version: "test-version"}
	var out bytes.Buffer
	require.NoError(t, cmd.run(&out))

	var response struct {
		Capabilities []map[string]any `json:"capabilities"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	byID := map[string]map[string]any{}
	for _, row := range response.Capabilities {
		byID[row["id"].(string)] = row
	}

	dropColumn := byID["drop-column"]
	assert.Equal(t, "ga", dropColumn["maturity"])
	assert.NotContains(t, dropColumn, "min_server_major", "a row every supported major runs omits min_server_major")

	partitionedFK := byID["add-foreign-key-not-valid-on-a-partitioned-parent"]
	assert.Equal(t, "ga", partitionedFK["maturity"])
	assert.Equal(t, float64(18), partitionedFK["min_server_major"], "PostgreSQL before 18 refuses this row's statement")

	planned := byID["add-column-with-volatile-default-now-gen-random-uuid"]
	require.NotNil(t, planned, "the planned row used here is in the registry")
	assert.Equal(t, "t2", planned["tier"])
	assert.NotContains(t, planned, "maturity", "a T2 row carries no maturity")
}

// New is the only place the binary's version reaches the capabilities
// output, so the wiring is pinned through New rather than by constructing
// the command directly.
func TestNewWiresVersionIntoCapabilitiesJSON(t *testing.T) {
	c := New("v9.9.9-test")
	c.Capabilities.JSON = true
	var out bytes.Buffer
	require.NoError(t, c.Capabilities.run(&out))

	var response capabilitiesResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	assert.Equal(t, "v9.9.9-test", response.Version)
}

// capabilityBlock is one operation as the text listing prints it: the name
// lines (indented two spaces) joined back into one string, and the
// attribute lines (indented four).
type capabilityBlock struct {
	name  string
	attrs []string
}

// parseCapabilitiesText splits the text listing back into area labels and
// operation blocks by indentation alone, independent of the renderer.
func parseCapabilitiesText(t *testing.T, text string) (areas []string, blocks []capabilityBlock) {
	t.Helper()
	for chunk := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n\n") {
		var block capabilityBlock
		var name []string
		for line := range strings.SplitSeq(chunk, "\n") {
			switch {
			case strings.HasPrefix(line, "    "):
				block.attrs = append(block.attrs, strings.TrimSpace(line))
			case strings.HasPrefix(line, "  "):
				require.Empty(t, block.attrs, "a name line follows the attributes in %q", chunk)
				name = append(name, strings.TrimSpace(line))
			default:
				require.True(t, strings.HasSuffix(line, ":"), "an unindented line is an area label: %q", line)
				areas = append(areas, strings.TrimSuffix(line, ":"))
			}
		}
		block.name = strings.Join(name, " ")
		blocks = append(blocks, block)
	}
	return areas, blocks
}

// The text listing is display-only, but the rows are content: every row is
// printed in registry order with its full operation name and owning tool
// class, never clipped, and with every attribute the row carries. The
// expectations are computed from the registry, not from the renderer's own
// helpers.
func TestCapabilitiesTextPrintsEveryRowInFull(t *testing.T) {
	rows, err := capabilities.Rows()
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, writeCapabilitiesText(&out, palette{}, rows))

	areas, blocks := parseCapabilitiesText(t, out.String())
	require.Len(t, blocks, len(rows), "one block per row")
	var wantAreas []string
	for i, row := range rows {
		if i == 0 || rows[i-1].Area != row.Area {
			wantAreas = append(wantAreas, string(row.Area))
		}
	}
	assert.Equal(t, wantAreas, areas, "each area is labeled once, in registry order")

	doors := map[capabilities.FrontDoorStatus]string{
		capabilities.DoorSupported:     "yes",
		capabilities.DoorRefused:       "ref",
		capabilities.DoorNotApplicable: "n/a",
	}
	var sawOwner, sawPreview, sawMinServer bool
	for i, row := range rows {
		block := blocks[i]
		assert.Equal(t, strings.Join(strings.Fields(row.Operation), " "), block.name, "row %s prints its whole name", row.ID)
		require.NotEmpty(t, block.attrs, row.ID)

		attrs := []string{string(row.StatusMark) + " " + string(row.Tier)}
		if row.Maturity != "" {
			attrs = append(attrs, string(row.Maturity))
		}
		attrs = append(attrs, string(row.EnginePath),
			"migrate: "+doors[row.FrontDoors.Migrate], "diff: "+doors[row.FrontDoors.Diff])
		assert.Equal(t, strings.Join(attrs, " · "), block.attrs[0], "row %s attribute line", row.ID)

		rest := block.attrs[1:]
		if row.Maturity == capabilities.MaturityPreview {
			sawPreview = true
			require.NotEmpty(t, rest, row.ID)
			assert.Equal(t, "preview: runs only with migrate --copy-and-swap", rest[0], "preview row %s names its opt-in flag", row.ID)
			rest = rest[1:]
		}
		if row.MinServerMajor != 0 {
			sawMinServer = true
			require.NotEmpty(t, rest, row.ID)
			assert.Equal(t, fmt.Sprintf("needs PostgreSQL %d or later", row.MinServerMajor), rest[0], "row %s names the oldest major it runs on", row.ID)
			rest = rest[1:]
		}
		if row.OwningToolClass != "" {
			sawOwner = true
			require.NotEmpty(t, rest, row.ID)
			assert.Equal(t, "owner: "+strings.Join(strings.Fields(row.OwningToolClass), " "), strings.Join(rest, " "), "row %s prints its whole owner", row.ID)
			rest = nil
		}
		assert.Empty(t, rest, "row %s has no other attribute lines", row.ID)
	}
	assert.True(t, sawOwner, "the registry has rows with an owning tool class")
	assert.True(t, sawPreview, "the registry has preview rows")
	assert.True(t, sawMinServer, "the registry has rows that need a later server major")

	for line := range strings.SplitSeq(out.String(), "\n") {
		assert.LessOrEqual(t, utf8.RuneCountInString(line), dryRunTextWidth, "line fits the wrap width the dry-run prose uses: %q", line)
	}
}

// An owner that wraps continues under the first word after "owner: ",
// not at the attribute indent.
func TestCapabilitiesTextAlignsAWrappedOwner(t *testing.T) {
	rows, err := capabilities.Rows()
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, writeCapabilitiesText(&out, palette{}, rows))

	assert.Contains(t, out.String(), "    owner: owner tooling (`ALTER TABLE ... SET (...)`, then declare the\n"+
		"           result in the file)\n")
}

// The two column-retype rows share a long prefix and differ in how they
// run: the binary-coercible one runs natively, the general one needs the
// copy-and-swap opt-in. Both names print whole and only the general one
// carries the opt-in line.
func TestCapabilitiesTextDistinguishesTheColumnRetypeRows(t *testing.T) {
	rows, err := capabilities.Rows()
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, writeCapabilitiesText(&out, palette{}, rows))

	assert.Contains(t, out.String(), "\n"+
		"  `ALTER COLUMN TYPE`, binary-coercible (proven against live column facts)\n"+
		"    ✅ t1 · ga · native_as_is · migrate: yes · diff: yes\n"+
		"\n")
	assert.Contains(t, out.String(), "\n"+
		"  `ALTER COLUMN TYPE`, general (or with `USING`)\n"+
		"    ✅ t1 · preview · copy_and_swap · migrate: yes · diff: yes\n"+
		"    preview: runs only with migrate --copy-and-swap\n"+
		"\n")
}

// A ga row that PostgreSQL before 18 refuses says so in the text, so a
// reader on an older server does not take `ga` to mean it runs there; the
// plain partitioned foreign key, which runs on every supported major
// through its own flow, carries no such line.
func TestCapabilitiesTextNamesTheOldestServerMajor(t *testing.T) {
	rows, err := capabilities.Rows()
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, writeCapabilitiesText(&out, palette{}, rows))

	assert.Contains(t, out.String(), "\n"+
		"  `ADD FOREIGN KEY ... NOT VALID` on a **partitioned parent**\n"+
		"    ✅ t1 · ga · native_safer_sequence · migrate: yes · diff: yes\n"+
		"    needs PostgreSQL 18 or later\n"+
		"\n")
	assert.Contains(t, out.String(), "\n"+
		"  `ADD FOREIGN KEY` on a **partitioned parent**\n"+
		"    ✅ t1 · ga · native_planned_flow · migrate: yes · diff: yes\n"+
		"\n")
}

// A row's extra lines print in a fixed order under its attribute line:
// the preview opt-in, the oldest server major, then the owner. No registry
// row carries all three, so a row built here pins the order.
func TestCapabilityBlockOrdersItsExtraLines(t *testing.T) {
	row := capabilities.Row{
		Operation:       "an operation",
		Tier:            capabilities.TierOne,
		StatusMark:      capabilities.StatusSupported,
		Maturity:        capabilities.MaturityPreview,
		EnginePath:      capabilities.PathCopyAndSwap,
		MinServerMajor:  18,
		OwningToolClass: "another tool",
		FrontDoors:      capabilities.FrontDoors{Migrate: capabilities.DoorSupported, Diff: capabilities.DoorSupported},
	}
	var b strings.Builder
	writeCapabilityBlock(&b, row)

	assert.Equal(t, "  an operation\n"+
		"    ✅ t1 · preview · copy_and_swap · migrate: yes · diff: yes\n"+
		"    preview: runs only with migrate --copy-and-swap\n"+
		"    needs PostgreSQL 18 or later\n"+
		"    owner: another tool\n", b.String())
}

// Color styles only the area labels, so the listing reads the same with
// NO_COLOR or when piped.
func TestCapabilitiesTextColorsOnlyAreaLabels(t *testing.T) {
	rows, err := capabilities.Rows()
	require.NoError(t, err)
	var plain, colored bytes.Buffer
	require.NoError(t, writeCapabilitiesText(&plain, palette{}, rows))
	require.NoError(t, writeCapabilitiesText(&colored, palette{enabled: true}, rows))

	assert.NotContains(t, plain.String(), "\x1b[")
	assert.True(t, strings.HasPrefix(colored.String(), ansiBold+"column_changes:"+ansiReset+"\n"), colored.String()[:40])
	assert.Equal(t, plain.String(), strings.NewReplacer(ansiBold, "", ansiReset, "").Replace(colored.String()))
}

func TestDoorLabel(t *testing.T) {
	tests := map[capabilities.FrontDoorStatus]string{
		capabilities.DoorSupported:     "yes",
		capabilities.DoorRefused:       "ref",
		capabilities.DoorNotApplicable: "n/a",
	}
	for status, want := range tests {
		assert.Equal(t, want, doorLabel(status), string(status))
	}
}
