package loadproof_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// runOutputTailBytes bounds how much of each of a run's two streams the
// kill proof's record keeps: a killed run prints a progress line per step,
// operation, or ten-percent mark, and every tenth poll that moves a line
// with no percent, which fits many times over, and a run
// that logs without bound is cut to its end, where it died.
const runOutputTailBytes = 16 << 10

// outputTail returns at most the last limit bytes of s. When it cuts s
// inside a line, it drops the partial line the cut leaves at the start,
// unless the kept bytes hold no other line; a cut on a line start keeps
// every line.
func outputTail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	tail := s[len(s)-limit:]
	if s[len(s)-limit-1] == '\n' {
		return tail
	}
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
		return tail[i+1:]
	}
	return tail
}

// keepOutput records the end of the binary's stdout and stderr on the run,
// with each stream's full size, so a reader sees how much was cut.
func (r *killRun) keepOutput(stdout, stderr string) {
	r.StdoutBytes, r.StdoutTail = len(stdout), outputTail(stdout, runOutputTailBytes)
	r.StderrBytes, r.StderrTail = len(stderr), outputTail(stderr, runOutputTailBytes)
}

// A stream within the bound is kept whole; a longer one is cut to its last
// bytes from the first whole line in them, every line kept when the cut
// falls on a line start, and a single line longer than the bound, its
// line break included, to its last bytes.
func TestOutputTailKeepsTheEndOfAStream(t *testing.T) {
	assert.Equal(t, "bb\ncc\n", outputTail("aa\nbb\ncc\n", 6), "a cut on a line start")
	assert.Equal(t, "xxx\n", outputTail("xxxxxxxxxxxxxxxxxx\n", 4), "a line whose break is the last byte kept")
	assert.Empty(t, outputTail("", 16))
	assert.Equal(t, "step 1/6  copy\n", outputTail("step 1/6  copy\n", 16))
	assert.Equal(t, "line three\n", outputTail("line one\nline two\nline three\n", 16))
	assert.Equal(t, "line two\nline three", outputTail("line one\nline two\nline three", 20))
	assert.Equal(t, "line three", outputTail("line one\nline two\nline three", 12))
	assert.Equal(t, "6789abcdef", outputTail("0123456789abcdef", 10))
}

// A run keeps the end of both streams and their full sizes.
func TestKeepOutputBoundsBothStreams(t *testing.T) {
	var r killRun
	long := strings.Repeat("step 2/6  copy  10.00%  2.0K/20.0K rows\n", 1000)
	r.keepOutput("", long)
	assert.Equal(t, 0, r.StdoutBytes)
	assert.Empty(t, r.StdoutTail)
	assert.Equal(t, len(long), r.StderrBytes)
	assert.LessOrEqual(t, len(r.StderrTail), runOutputTailBytes)
	assert.True(t, strings.HasPrefix(r.StderrTail, "step 2/6"), "the tail starts at a whole line")
	assert.True(t, strings.HasSuffix(long, r.StderrTail))
}
