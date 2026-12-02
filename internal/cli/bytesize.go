package cli

import "github.com/block/pg-sprite/internal/bytesize"

// byteSize is a flag type for human-readable sizes ("512MiB", "1GiB", plain
// bytes), read by bytesize.Parse.
type byteSize int64

// UnmarshalText implements encoding.TextUnmarshaler so kong can parse the
// flag directly.
func (b *byteSize) UnmarshalText(text []byte) error {
	n, err := bytesize.Parse(string(text))
	if err != nil {
		return err
	}
	*b = byteSize(n)
	return nil
}
