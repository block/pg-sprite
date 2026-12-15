package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// scratchBinaryRepository is the Maven repository the embedded server's
// binaries are downloaded from. The builds are those of the zonky
// embedded-postgres-binaries project, which the embedded-postgres module
// runs.
const scratchBinaryRepository = "https://repo1.maven.org/maven2"

// scratchNoRemoteFetch is the repository URL handed to the embedded-postgres
// module. pg-sprite downloads and checks the binaries itself before the
// module starts, so the module never needs to fetch; this address refuses
// every connection, so a build pg-sprite did not check is never fetched
// unchecked.
const scratchNoRemoteFetch = "http://127.0.0.1:1"

// scratchDownloadTimeout bounds the download of one build, which happens
// once per version and platform.
const scratchDownloadTimeout = 5 * time.Minute

// scratchDownloadMaxBytes bounds the size of a downloaded build. The
// largest pinned build is under 40 MiB.
const scratchDownloadMaxBytes = 128 << 20

// scratchBinaryPlatform names the build of the running platform the way the
// zonky project names it, and false for a platform pg-sprite pins no build
// of: anything other than macOS or glibc Linux on amd64 or arm64.
func scratchBinaryPlatform() (string, bool) {
	return binaryPlatform(runtime.GOOS, runtime.GOARCH, isAlpineLinux())
}

// binaryPlatform is scratchBinaryPlatform for a given platform.
func binaryPlatform(goos, goarch string, alpine bool) (string, bool) {
	if goos == "linux" && alpine {
		return "", false
	}
	switch goos + "/" + goarch {
	case "darwin/amd64":
		return "darwin-amd64", true
	case "darwin/arm64":
		return "darwin-arm64v8", true
	case "linux/amd64":
		return "linux-amd64", true
	case "linux/arm64":
		return "linux-arm64v8", true
	default:
		return "", false
	}
}

// isAlpineLinux reports whether the system is Alpine Linux, whose musl
// build pg-sprite pins none of.
func isAlpineLinux() bool {
	_, err := os.Stat("/etc/alpine-release")
	return err == nil
}

// scratchBinarySHA256 returns the SHA-256 of the .txz archive of a build,
// and false for a build pg-sprite pins none of. The hashes are pinned in
// the repository, so a build that changes on the repository it is
// downloaded from, or in the cache it is kept in, is never run.
func scratchBinarySHA256(version embeddedpostgres.PostgresVersion, platform string) (string, bool) {
	switch string(version) + " " + platform {
	case "14.18.0 darwin-amd64":
		return "0c7119d45e4c64b97751a8a913f4be8d4395f5b319384d5577b77641f8d54e9c", true
	case "14.18.0 darwin-arm64v8":
		return "6392f1364c5b888c59299b287f8b73aab4e224ed096736fcd7a8736d5257f6da", true
	case "14.18.0 linux-amd64":
		return "e312ed49c5dd7de399019d96e68045660cb8ffd05c63464cc790fec8d1196ecf", true
	case "14.18.0 linux-arm64v8":
		return "e5e94c4cca9a04277670e5f97b023eba342c49ba469d4fbb7551029c5821390c", true
	case "15.13.0 darwin-amd64":
		return "b598f5282af8b765ba7c2814c08d02bd36ce9d276a8c2c7276aa060307b09b3f", true
	case "15.13.0 darwin-arm64v8":
		return "8418bb83a4aceeecaba2b3eab012d1aa75763550490b8d20624c1456b76e90c6", true
	case "15.13.0 linux-amd64":
		return "ea2ce47da4b49c18ba26356c6e1b7284a38670448cd82d6aa764761e9362c21c", true
	case "15.13.0 linux-arm64v8":
		return "b971980ee29b6160d6b54919c40ce1fa7e1a0023539136e53efd40e18d73315a", true
	case "16.9.0 darwin-amd64":
		return "4bd733c160b0bdcc8fa4ba50ce1abebdbf3db3825dd2139f5504a24b7ed227f3", true
	case "16.9.0 darwin-arm64v8":
		return "090e91773217f8d3d222699a6da2bf5533ffab8c6b65b14df63cba3b1b63ea5a", true
	case "16.9.0 linux-amd64":
		return "53146949c7fb36014091ac8db42529ab9b923b4a06d0c0d9087694e9c296feef", true
	case "16.9.0 linux-arm64v8":
		return "c0dc09808068c99357cc9fbf9b4ecb6df1c0725f678cc2d6bfa68a48d6ef1062", true
	case "17.5.0 darwin-amd64":
		return "9418e2e93bf4a767dcd56b417c0b823ab237f935ad2460df1ce43ed65ea017c3", true
	case "17.5.0 darwin-arm64v8":
		return "746918d0d88eb766e51b43d93ac0d4dbcd6730ff0ac61399a4fcfd626d6ea287", true
	case "17.5.0 linux-amd64":
		return "8f438e206259d3ec5be6fb8ee6180f5d46234156659ed1238f6ab4806cfccf0f", true
	case "17.5.0 linux-arm64v8":
		return "b931564ba20d4009d70c37ceb27109213f696cfd507c4ecb769c6d6762454a1c", true
	case "18.3.0 darwin-amd64":
		return "2c5f22fa675ee78264a2ea8c7543310c32590465a4f72fb4287ca65ec484f7dd", true
	case "18.3.0 darwin-arm64v8":
		return "61f9b7026404f15abd4ec7e5724f672795c08cecc58ece212f85da3bf4de2b91", true
	case "18.3.0 linux-amd64":
		return "e09b13df10e9df257275d498b19b8c214a3e86d7a5d8cd263b0860e308e8b0b6", true
	case "18.3.0 linux-arm64v8":
		return "f9695b61cff9e5c9b8e02a938158740a711c7a55304dd49ca634c8b947bf6b27", true
	default:
		return "", false
	}
}

// scratchBinaryCacheDir is where downloaded builds are kept between runs:
// pg-sprite/embedded-postgres under the user's cache directory.
func scratchBinaryCacheDir() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("find the user cache directory for the embedded PostgreSQL build (or pass --scratch-url to plan on a server of your own): %w", err)
	}
	return filepath.Join(dir, "pg-sprite", "embedded-postgres"), nil
}

// scratchBinary is one pinned build: where it is downloaded from, where it
// is kept, and the SHA-256 its archive has to have.
type scratchBinary struct {
	url    string
	path   string
	sha256 string
}

// pinnedScratchBinary returns the build of version for the running
// platform, kept in cacheDir under the file name the embedded-postgres
// module looks for there.
func pinnedScratchBinary(repository, cacheDir string, version embeddedpostgres.PostgresVersion) (scratchBinary, error) {
	platform, ok := scratchBinaryPlatform()
	if !ok {
		return scratchBinary{}, fmt.Errorf("pg-sprite pins no embedded PostgreSQL build for %s/%s. Pass --scratch-url to plan on a server of your own", runtime.GOOS, runtime.GOARCH)
	}
	sum, ok := scratchBinarySHA256(version, platform)
	if !ok {
		return scratchBinary{}, fmt.Errorf("pg-sprite pins no embedded PostgreSQL %s build for %s. Pass --scratch-url to plan on a server of your own", version, platform)
	}
	artifact := "embedded-postgres-binaries-" + platform
	return scratchBinary{
		url:    fmt.Sprintf("%s/io/zonky/test/postgres/%s/%s/%s-%s.jar", repository, artifact, version, artifact, version),
		path:   filepath.Join(cacheDir, fmt.Sprintf("%s-%s.txz", artifact, version)),
		sha256: sum,
	}, nil
}

// ensure makes the build's archive present in its cache file and checks it
// against the pinned SHA-256, downloading it when it is missing. A cached
// archive that does not match is downloaded again. The download follows
// ctx, so an interrupted run stops it, and is bounded in time and size.
func (b scratchBinary) ensure(ctx context.Context, client *http.Client, notice io.Writer) error {
	cached, err := os.ReadFile(b.path)
	switch {
	case err == nil && sha256Hex(cached) == b.sha256:
		return nil
	case err == nil:
		_, _ = fmt.Fprintf(notice, "pg-sprite: the cached embedded PostgreSQL build %s does not match its pinned SHA-256, so it is downloaded again\n", b.path)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("read the cached embedded PostgreSQL build %s: %w", b.path, err)
	}
	_, _ = fmt.Fprintf(notice, "pg-sprite: downloading the embedded PostgreSQL build from %s, once for this version\n", b.url)
	archive, err := b.download(ctx, client)
	if err != nil {
		return err
	}
	return writeFileAtomically(b.path, archive)
}

// download fetches the build's jar and returns the .txz archive inside it,
// after checking the archive against the pinned SHA-256.
func (b scratchBinary) download(ctx context.Context, client *http.Client) (archive []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, scratchDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url, nil)
	if err != nil {
		return nil, fmt.Errorf("download the embedded PostgreSQL build from %s: %w", b.url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download the embedded PostgreSQL build from %s (or pass --scratch-url to plan on a server of your own): %w", b.url, err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			archive, err = nil, fmt.Errorf("close the download of the embedded PostgreSQL build from %s: %w", b.url, closeErr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download the embedded PostgreSQL build from %s: the server answered %s", b.url, resp.Status)
	}
	jar, err := io.ReadAll(io.LimitReader(resp.Body, scratchDownloadMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download the embedded PostgreSQL build from %s (or pass --scratch-url to plan on a server of your own): %w", b.url, err)
	}
	if len(jar) > scratchDownloadMaxBytes {
		return nil, fmt.Errorf("the embedded PostgreSQL build at %s is larger than %d MiB, so it is not used", b.url, scratchDownloadMaxBytes>>20)
	}
	archive, err = txzInJar(jar)
	if err != nil {
		return nil, fmt.Errorf("read the embedded PostgreSQL build downloaded from %s: %w", b.url, err)
	}
	if got := sha256Hex(archive); got != b.sha256 {
		return nil, fmt.Errorf("the embedded PostgreSQL build downloaded from %s has SHA-256 %s, not the %s pg-sprite pins for it, so it is not used", b.url, got, b.sha256)
	}
	return archive, nil
}

// txzInJar returns the one .txz archive a build's jar holds.
func txzInJar(jar []byte) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(jar), int64(len(jar)))
	if err != nil {
		return nil, fmt.Errorf("open the jar: %w", err)
	}
	for _, file := range reader.File {
		if file.FileInfo().IsDir() || !strings.HasSuffix(file.Name, ".txz") {
			continue
		}
		entry, err := file.Open()
		if err != nil {
			return nil, fmt.Errorf("open %s in the jar: %w", file.Name, err)
		}
		archive, readErr := io.ReadAll(io.LimitReader(entry, scratchDownloadMaxBytes+1))
		closeErr := entry.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return nil, fmt.Errorf("read %s in the jar: %w", file.Name, err)
		}
		if len(archive) > scratchDownloadMaxBytes {
			return nil, fmt.Errorf("%s in the jar is larger than %d MiB", file.Name, scratchDownloadMaxBytes>>20)
		}
		return archive, nil
	}
	return nil, errors.New("the jar holds no .txz archive")
}

// writeFileAtomically writes data to path through a temporary file in the
// same directory, so a concurrent run never reads a partial file.
func writeFileAtomically(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the embedded PostgreSQL cache directory %s: %w", filepath.Dir(path), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".download-*")
	if err != nil {
		return fmt.Errorf("cache the embedded PostgreSQL build in %s: %w", filepath.Dir(path), err)
	}
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return removeAfter(tmp.Name(), fmt.Errorf("cache the embedded PostgreSQL build in %s: %w", tmp.Name(), err))
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return removeAfter(tmp.Name(), fmt.Errorf("cache the embedded PostgreSQL build as %s: %w", path, err))
	}
	return nil
}

// removeAfter removes a temporary file after cause, returning cause with
// any failure to remove it.
func removeAfter(name string, cause error) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("remove %s: %w", name, err))
	}
	return cause
}

// sha256Hex is the lowercase hex SHA-256 of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
