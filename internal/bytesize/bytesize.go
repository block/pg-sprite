// Package bytesize parses the human-readable sizes the CLI's size flags take
// ("512MiB", "1GiB", plain bytes), so the CLI and the load proofs that hand
// it the same figures read them with one parser.
package bytesize

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// suffixMultiplier maps an accepted (lowercased) size suffix to its
// multiplier; ok is false for anything unrecognized. All suffixes are binary
// multiples — PostgreSQL's own convention for size units.
func suffixMultiplier(suffix string) (mult int64, ok bool) {
	switch suffix {
	case "", "b":
		return 1, true
	case "kb", "kib":
		return 1 << 10, true
	case "mb", "mib":
		return 1 << 20, true
	case "gb", "gib":
		return 1 << 30, true
	case "tb", "tib":
		return 1 << 40, true
	default:
		return 0, false
	}
}

// Parse reads text as a positive whole number of bytes with an optional
// binary unit (B, KiB, MiB, GiB, TiB; KB, MB, GB, TB are binary too), case
// insensitive, with surrounding and inner whitespace ignored. Every trailing
// letter is read as the unit, so an unknown unit is reported as typed.
func Parse(text string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(text))
	digits := strings.TrimRightFunc(s, func(r rune) bool { return r == ' ' || unicode.IsLetter(r) })
	suffix := strings.TrimSpace(s[len(digits):])
	mult, ok := suffixMultiplier(suffix)
	if !ok {
		return 0, fmt.Errorf("unknown size suffix %q in %q (use B, KiB, MiB, GiB, or TiB)", suffix, text)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(digits), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse size %q: %w", text, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("size must be positive, got %q", text)
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("size %q overflows int64 bytes", text)
	}
	return n * mult, nil
}
