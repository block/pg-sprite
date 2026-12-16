package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jarHolding builds a jar, as the zonky project publishes them, that holds
// one .txz archive with the given bytes.
func jarHolding(t *testing.T, archive []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("postgres-linux-x86_64.txz")
	require.NoError(t, err)
	_, err = f.Write(archive)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// The embedded server's build is run only when its archive has the SHA-256
// pinned in the repository. A first run downloads it once into the cache,
// a later run reads it from there without the network, and a cached file
// that changed is downloaded again. A build the repository serves with any
// other content is never cached, whatever checksum the repository
// publishes beside it.
func TestScratchBinaryRunsOnlyThePinnedBuild(t *testing.T) {
	archive := []byte("the pinned archive")
	var served atomic.Value
	served.Store(jarHolding(t, archive))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(served.Load().([]byte))
	}))
	t.Cleanup(server.Close)
	binary := scratchBinary{url: server.URL + "/build.jar", path: filepath.Join(t.TempDir(), "cache", "build.txz"), sha256: sha256Hex(archive)}

	require.NoError(t, binary.ensure(t.Context(), server.Client(), io.Discard))
	cached, err := os.ReadFile(binary.path)
	require.NoError(t, err)
	assert.Equal(t, archive, cached)
	assert.Equal(t, int32(1), requests.Load())

	require.NoError(t, binary.ensure(t.Context(), server.Client(), io.Discard))
	assert.Equal(t, int32(1), requests.Load(), "a cached build is not downloaded again")

	require.NoError(t, os.WriteFile(binary.path, []byte("changed in the cache"), 0o600))
	require.NoError(t, binary.ensure(t.Context(), server.Client(), io.Discard))
	assert.Equal(t, int32(2), requests.Load(), "a cached build that does not match its pin is downloaded again")
	cached, err = os.ReadFile(binary.path)
	require.NoError(t, err)
	assert.Equal(t, archive, cached)

	require.NoError(t, os.Remove(binary.path))
	served.Store(jarHolding(t, []byte("another build")))
	err = binary.ensure(t.Context(), server.Client(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not the "+sha256Hex(archive)+" pg-sprite pins for it, so it is not used")
	assert.NoFileExists(t, binary.path)
	entries, err := os.ReadDir(filepath.Dir(binary.path))
	require.NoError(t, err)
	assert.Empty(t, entries, "no partial download is left in the cache")
}

// A download that fails, or that the operator interrupts, fails the run
// without caching anything, and an interrupted one returns at once rather
// than waiting for the repository.
func TestScratchBinaryDownloadFailsWithoutCaching(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing.jar" {
			http.NotFound(w, r)
			return
		}
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	cache := t.TempDir()

	missing := scratchBinary{url: server.URL + "/missing.jar", path: filepath.Join(cache, "missing.txz"), sha256: sha256Hex(nil)}
	err := missing.ensure(t.Context(), server.Client(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the server answered 404 Not Found")

	ctx, cancel := context.WithCancel(t.Context())
	stalled := scratchBinary{url: server.URL + "/stalled.jar", path: filepath.Join(cache, "stalled.txz"), sha256: sha256Hex(nil)}
	done := make(chan error, 1)
	go func() { done <- stalled.ensure(ctx, server.Client(), io.Discard) }()
	cancel()
	err = <-done
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "or pass --scratch-url to plan on a server of your own")

	entries, err := os.ReadDir(cache)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// Every major --scratch-version accepts has a pinned build for each
// platform pg-sprite runs on, and the platforms are named as the zonky
// project names its builds, which is the file name the embedded-postgres
// module looks for in the cache.
func TestEveryScratchVersionIsPinnedOnEveryPlatform(t *testing.T) {
	platforms := map[string]string{"darwin/amd64": "darwin-amd64", "darwin/arm64": "darwin-arm64v8", "linux/amd64": "linux-amd64", "linux/arm64": "linux-arm64v8"}
	for goosArch, want := range platforms {
		goos, goarch, _ := strings.Cut(goosArch, "/")
		platform, ok := binaryPlatform(goos, goarch, false)
		require.True(t, ok, goosArch)
		assert.Equal(t, want, platform)
		for major := 14; major <= 18; major++ {
			version, ok := scratchServerVersion(major)
			require.True(t, ok)
			sum, ok := scratchBinarySHA256(version, platform)
			assert.True(t, ok, "%s on %s", version, platform)
			assert.Len(t, sum, 64)
		}
	}
	for _, unpinned := range []struct {
		goos, goarch string
		alpine       bool
	}{{"linux", "amd64", true}, {"windows", "amd64", false}, {"linux", "arm", false}} {
		_, ok := binaryPlatform(unpinned.goos, unpinned.goarch, unpinned.alpine)
		assert.False(t, ok, "%+v", unpinned)
	}

	binary, err := pinnedScratchBinary("https://repo.example", "/cache", embeddedpostgres.V16)
	if platform, ok := scratchBinaryPlatform(); ok {
		require.NoError(t, err)
		assert.Equal(t, "https://repo.example/io/zonky/test/postgres/embedded-postgres-binaries-"+platform+"/16.9.0/embedded-postgres-binaries-"+platform+"-16.9.0.jar", binary.url)
		assert.Equal(t, "/cache/embedded-postgres-binaries-"+platform+"-16.9.0.txz", binary.path)
	} else {
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Pass --scratch-url to plan on a server of your own")
	}
}

// The embedded-postgres module writes the server's log to a file in the
// system temporary directory that it never removes. The run removes the
// one file that appeared while its server started. When another run
// started a server at the same moment, the files cannot be told apart, so
// both are left and the log says so.
func TestStartedLogFileClaimsOnlyAFileItCanTellApart(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	before, err := embeddedLogFiles()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "embedded_postgres_log1"), nil, 0o600))
	name, err := startedLogFile(before, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(tmp, "embedded_postgres_log1"), name)

	require.NoError(t, os.WriteFile(filepath.Join(tmp, "embedded_postgres_log2"), nil, 0o600))
	name, err = startedLogFile(before, io.Discard)
	require.NoError(t, err)
	assert.Empty(t, name, "no file is claimed when two appeared")
	require.NoError(t, removeLogFile(name, nil))
	assert.FileExists(t, filepath.Join(tmp, "embedded_postgres_log1"), "a file it cannot tell apart is left in place")
	assert.FileExists(t, filepath.Join(tmp, "embedded_postgres_log2"))
}

// A server that cannot be stopped fails the run and names the directory its
// files are left in, so the operator can stop it and remove them.
func TestScratchServerStopNamesWhatIsLeftBehind(t *testing.T) {
	dir := t.TempDir()
	server := &scratchServer{dir: dir, process: embeddedpostgres.NewDatabase()}
	err := server.stop()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stop the embedded PostgreSQL server, whose files are left in "+dir)
	assert.DirExists(t, dir)
}

// The embedded server's own output goes to the diagnostics stream under
// --debug and nowhere otherwise, never to stdout, which carries the plans.
func TestScratchServerLogGoesToDiagnosticsOnlyUnderDebug(t *testing.T) {
	var diag strings.Builder
	diff := &DiffCmd{}
	diff.diagOut = &diag
	assert.Equal(t, io.Discard, diff.scratchServerLog())
	diff.Debug = true
	assert.Equal(t, &diag, diff.scratchServerLog())
}

// A run that leaves out --scratch-version says on stderr which major it
// plans on, since the plan depends on it. A run that names one says
// nothing.
func TestDiffSourceDirNamesTheDefaultScratchVersion(t *testing.T) {
	var diag strings.Builder
	diff := &DiffCmd{}
	diff.diagOut = &diag
	diff.noteDefaultScratchVersion()
	assert.Equal(t, defaultScratchServerVersion, diff.scratchVersion())
	assert.NotEmpty(t, diag.String(), "a run on the default major says so")

	diag.Reset()
	diff.ScratchVersion = 14
	diff.noteDefaultScratchVersion()
	assert.Equal(t, 14, diff.scratchVersion())
	assert.Empty(t, diag.String(), "a run that names its major says nothing")
}

// A port something listens on is taken, and one nothing listens on is not,
// which is how a start that lost its port to another process is told from
// one that failed for another reason.
func TestLoopbackPortTaken(t *testing.T) {
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := uint32(listener.Addr().(*net.TCPAddr).Port)
	taken, err := loopbackPortTaken(t.Context(), port)
	require.NoError(t, err)
	assert.True(t, taken)
	require.NoError(t, listener.Close())
	taken, err = loopbackPortTaken(t.Context(), port)
	require.NoError(t, err)
	assert.False(t, taken)
}
