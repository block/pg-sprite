package bytesize

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Parse is the one reader of the CLI's size flags (--free-disk,
// --slot-lag-ceiling, --max-table-size) and of the load proofs'
// LOAD_PROOF_FREE_DISK, so this table is the accepted syntax for all of them.
// The error text is what the CLI prints for a refused flag value.
func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    int64
		wantErr string
	}{
		{name: "bare bytes", in: "1024", want: 1024},
		{name: "largest bare count", in: "9223372036854775807", want: 9223372036854775807},
		{name: "B", in: "512B", want: 512},
		{name: "b lowercase", in: "512b", want: 512},
		{name: "KiB", in: "4KiB", want: 4 << 10},
		{name: "KB is binary", in: "4KB", want: 4 << 10},
		{name: "kb lowercase", in: "4kb", want: 4 << 10},
		{name: "MiB", in: "100MiB", want: 100 << 20},
		{name: "mb lowercase", in: "100mb", want: 100 << 20},
		{name: "GiB", in: "1GiB", want: 1 << 30},
		{name: "GIB uppercase", in: "1GIB", want: 1 << 30},
		{name: "gb lowercase", in: "10gb", want: 10 << 30},
		{name: "TiB", in: "2TiB", want: 2 << 40},
		{name: "tb lowercase", in: "2tb", want: 2 << 40},
		{name: "largest TiB count", in: "8388607TiB", want: 8388607 << 40},
		{name: "space before unit", in: "512 MiB", want: 512 << 20},
		{name: "surrounding spaces", in: " 8 MiB ", want: 8 << 20},
		{name: "surrounding tab and newline", in: "\t40GiB\n", want: 40 << 30},

		{name: "empty", in: "", wantErr: `parse size "": strconv.ParseInt: parsing "": invalid syntax`},
		{name: "only spaces", in: "   ", wantErr: `parse size "   ": strconv.ParseInt: parsing "": invalid syntax`},
		{name: "unit without number", in: "GiB", wantErr: `parse size "GiB": strconv.ParseInt: parsing "": invalid syntax`},
		{name: "word", in: "lots", wantErr: `unknown size suffix "lots" in "lots" (use B, KiB, MiB, GiB, or TiB)`},
		{name: "fraction", in: "1.5GiB", wantErr: `parse size "1.5GiB": strconv.ParseInt: parsing "1.5": invalid syntax`},
		{name: "unknown letter before B", in: "1XB", wantErr: `unknown size suffix "xb" in "1XB" (use B, KiB, MiB, GiB, or TiB)`},
		{name: "doubled unit", in: "1kk", wantErr: `unknown size suffix "kk" in "1kk" (use B, KiB, MiB, GiB, or TiB)`},
		{name: "truncated unit", in: "1Gi", wantErr: `unknown size suffix "gi" in "1Gi" (use B, KiB, MiB, GiB, or TiB)`},
		{name: "PiB is not offered", in: "40 PiB", wantErr: `unknown size suffix "pib" in "40 PiB" (use B, KiB, MiB, GiB, or TiB)`},
		{name: "zero", in: "0", wantErr: `size must be positive, got "0"`},
		{name: "zero with unit", in: "0GiB", wantErr: `size must be positive, got "0GiB"`},
		{name: "negative", in: "-5MiB", wantErr: `size must be positive, got "-5MiB"`},
		{name: "bare count past int64", in: "9223372036854775808", wantErr: `parse size "9223372036854775808": strconv.ParseInt: parsing "9223372036854775808": value out of range`},
		{name: "GiB overflows after multiplying", in: "9999999999GiB", wantErr: `size "9999999999GiB" overflows int64 bytes`},
		{name: "TiB overflows after multiplying", in: "8388608TiB", wantErr: `size "8388608TiB" overflows int64 bytes`},
		{name: "KiB overflows after multiplying", in: "9223372036854775807KiB", wantErr: `size "9223372036854775807KiB" overflows int64 bytes`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.in)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// The number error stays reachable through the wrap, so a caller can tell a
// value past int64 from one that is not a number at all.
func TestParseKeepsTheNumberErrorInTheChain(t *testing.T) {
	_, err := Parse("9223372036854775808")
	require.ErrorIs(t, err, strconv.ErrRange)

	_, err = Parse("1.5GiB")
	require.ErrorIs(t, err, strconv.ErrSyntax)
}
