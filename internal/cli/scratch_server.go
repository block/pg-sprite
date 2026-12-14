package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// isScratchServerVersion reports whether --scratch-version names a major
// pg-sprite can start an embedded server of.
func isScratchServerVersion(major int) bool {
	_, ok := scratchServerVersion(major)
	return ok
}

// scratchServerVersion returns the embedded build a --source-dir run starts
// for a PostgreSQL major when --scratch-url is not given, and false for a
// major pg-sprite does not support.
func scratchServerVersion(major int) (embeddedpostgres.PostgresVersion, bool) {
	switch major {
	case 14:
		return embeddedpostgres.V14, true
	case 15:
		return embeddedpostgres.V15, true
	case 16:
		return embeddedpostgres.V16, true
	case 17:
		return embeddedpostgres.V17, true
	case 18:
		return embeddedpostgres.V18, true
	default:
		return "", false
	}
}

// defaultScratchServerVersion is the major started when --scratch-version
// is not given: the newest pg-sprite supports.
const defaultScratchServerVersion = 18

// scratchServerStartTimeout bounds the embedded server's start, from
// initdb to accepting connections. The download of the binaries on a first
// run comes before it and has a bound of its own, scratchDownloadTimeout.
const scratchServerStartTimeout = 60 * time.Second

// scratchServerStartAttempts bounds the starts of the embedded server. The
// port it is given is free when it is picked, but another process can take
// it before the server binds it, so a start that failed on a port taken
// since is tried again on another.
const scratchServerStartAttempts = 3

// scratchServerUser is the superuser of the embedded server. Its password is
// random per run.
const scratchServerUser = "sprite"

// scratchServer is a PostgreSQL server a --source-dir run starts for itself
// when --scratch-url is not given, and stops when the run ends.
type scratchServer struct {
	url     string
	dir     string
	logFile string
	process *embeddedpostgres.EmbeddedPostgres
}

// embeddedLogPattern matches the file the embedded-postgres module copies
// the server's output into. The module creates it in the system temporary
// directory, not in the runtime path it is given, and never removes it, so
// the run that started the server removes it.
const embeddedLogPattern = "embedded_postgres_log*"

// embeddedLogFiles lists the files in the system temporary directory that
// embeddedLogPattern matches.
func embeddedLogFiles() (map[string]bool, error) {
	names, err := filepath.Glob(filepath.Join(os.TempDir(), embeddedLogPattern))
	if err != nil {
		return nil, fmt.Errorf("list the embedded PostgreSQL log files in %s: %w", os.TempDir(), err)
	}
	files := make(map[string]bool, len(names))
	for _, name := range names {
		files[name] = true
	}
	return files, nil
}

// startedLogFile returns the one log file that appeared while the server
// started. When another run started a server at the same moment, more than
// one appears and they cannot be told apart, so it returns "" and leaves
// them in place.
func startedLogFile(before map[string]bool, log io.Writer) (string, error) {
	after, err := embeddedLogFiles()
	if err != nil {
		return "", err
	}
	var added []string
	for name := range after {
		if !before[name] {
			added = append(added, name)
		}
	}
	if len(added) != 1 {
		_, _ = fmt.Fprintf(log, "leaving %d embedded PostgreSQL log files in %s, since another server started at the same moment\n", len(added), os.TempDir())
		return "", nil
	}
	return added[0], nil
}

// scratchServerOptions say which embedded server a --source-dir run starts
// and where its binaries come from.
type scratchServerOptions struct {
	major int
	// cacheDir keeps the downloaded builds between runs.
	cacheDir string
	// repository is the Maven repository builds are downloaded from.
	repository string
	client     *http.Client
	// log receives the server's own output.
	log io.Writer
	// notice receives the one-line notices an operator reads on stderr, such
	// as a first run's download.
	notice io.Writer
	// settings are server settings added to pg-sprite's own.
	settings map[string]string
}

// startScratchServer starts an embedded PostgreSQL of the given major on a
// free loopback port, with its binaries, data, and logs in a new temporary
// directory of its own, so runs side by side never share one. The build is
// downloaded once into opts.cacheDir and checked against the SHA-256
// pg-sprite pins for it on every run. The server takes no disk durability,
// since nothing on it outlives the run.
func startScratchServer(ctx context.Context, opts scratchServerOptions) (*scratchServer, error) {
	version, ok := scratchServerVersion(opts.major)
	if !ok {
		return nil, fmt.Errorf("--scratch-version %d is not a PostgreSQL major pg-sprite supports: use 14, 15, 16, 17, or 18", opts.major)
	}
	binary, err := pinnedScratchBinary(opts.repository, opts.cacheDir, version)
	if err != nil {
		return nil, err
	}
	if err := binary.ensure(ctx, opts.client, opts.notice); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "pg-sprite-scratch-")
	if err != nil {
		return nil, fmt.Errorf("create a directory for the embedded PostgreSQL server: %w", err)
	}
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return nil, cleanUpScratchDir(dir, fmt.Errorf("make a password for the embedded PostgreSQL server: %w", err))
	}
	password := hex.EncodeToString(secret)
	settings := map[string]string{
		"listen_addresses":        "127.0.0.1",
		"unix_socket_directories": "",
		"fsync":                   "off",
	}
	maps.Copy(settings, opts.settings)
	for attempt := 1; ; attempt++ {
		port, err := freeLoopbackPort(ctx)
		if err != nil {
			return nil, cleanUpScratchDir(dir, err)
		}
		process := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
			Version(version).
			Port(port).
			Username(scratchServerUser).
			Password(password).
			Database("postgres").
			CachePath(opts.cacheDir).
			BinaryRepositoryURL(scratchNoRemoteFetch).
			RuntimePath(dir).
			BinariesPath(filepath.Join(dir, "bin")).
			DataPath(filepath.Join(dir, "data")).
			StartTimeout(scratchServerStartTimeout).
			StartParameters(settings).
			Logger(opts.log))
		logsBefore, err := embeddedLogFiles()
		if err != nil {
			return nil, cleanUpScratchDir(dir, err)
		}
		startErr := process.Start()
		logFile, err := startedLogFile(logsBefore, opts.log)
		if err != nil {
			return nil, cleanUpScratchDir(dir, errors.Join(startErr, err))
		}
		if startErr == nil {
			serverURL := url.URL{
				Scheme:   "postgres",
				User:     url.UserPassword(scratchServerUser, password),
				Host:     net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(port), 10)),
				Path:     "/postgres",
				RawQuery: "sslmode=disable",
			}
			return &scratchServer{url: serverURL.String(), dir: dir, logFile: logFile, process: process}, nil
		}
		if err := removeLogFile(logFile, nil); err != nil {
			return nil, cleanUpScratchDir(dir, errors.Join(startErr, err))
		}
		if attempt < scratchServerStartAttempts {
			taken, err := loopbackPortTaken(ctx, port)
			if err != nil {
				return nil, cleanUpScratchDir(dir, errors.Join(startErr, err))
			}
			if taken {
				_, _ = fmt.Fprintf(opts.log, "port %d was taken before the embedded PostgreSQL server bound it, so it starts again on another\n", port)
				continue
			}
		}
		return nil, cleanUpScratchDir(dir, &scratchServerStartError{major: opts.major, attempts: attempt, err: startErr})
	}
}

// stop stops the server and removes its directory and log file.
func (s *scratchServer) stop() error {
	if err := s.process.Stop(); err != nil {
		return fmt.Errorf("stop the embedded PostgreSQL server, whose files are left in %s: %w", s.dir, err)
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return removeLogFile(s.logFile, fmt.Errorf("remove the embedded PostgreSQL server's files from %s: %w", s.dir, err))
	}
	return removeLogFile(s.logFile, nil)
}

// removeLogFile removes the server's log file, when one was found, and
// returns cause with any failure to remove it.
func removeLogFile(name string, cause error) error {
	if name == "" {
		return cause
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("remove the embedded PostgreSQL log file %s: %w", name, err))
	}
	return cause
}

// freeLoopbackPort returns a TCP port on 127.0.0.1 that nothing listened on
// when it was asked for.
func freeLoopbackPort(ctx context.Context) (uint32, error) {
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find a free port for the embedded PostgreSQL server: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return 0, fmt.Errorf("release the port found for the embedded PostgreSQL server: %w", err)
	}
	return uint32(port), nil
}

// loopbackPortTaken reports whether port of 127.0.0.1 cannot be bound,
// because something listens on it. An error is a failure to release the
// port after binding it to check.
func loopbackPortTaken(ctx context.Context, port uint32) (bool, error) {
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(port), 10)))
	if err != nil {
		return true, nil
	}
	if err := listener.Close(); err != nil {
		return false, fmt.Errorf("release port %d after checking whether it was taken: %w", port, err)
	}
	return false, nil
}

// scratchServerStartError is a failed start of the embedded server, after
// attempts tries, each on its own port.
type scratchServerStartError struct {
	major    int
	attempts int
	err      error
}

func (e *scratchServerStartError) Error() string {
	return fmt.Sprintf("start an embedded PostgreSQL %d server to plan on (or pass --scratch-url to plan on a server of your own): %v", e.major, e.err)
}

func (e *scratchServerStartError) Unwrap() error { return e.err }

// cleanUpScratchDir removes the directory of a server that never started,
// returning cause with any failure to remove it.
func cleanUpScratchDir(dir string, cause error) error {
	if err := os.RemoveAll(dir); err != nil {
		return errors.Join(cause, fmt.Errorf("remove %s: %w", dir, err))
	}
	return cause
}
