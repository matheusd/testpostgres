package testpostgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

const (
	// DatabaseURLEnv is the environment variable passed to child commands.
	DatabaseURLEnv = "TESTPOSTGRES_DATABASE_URL"
	// ArtifactCacheEnv is the conventional environment variable for the
	// verified PostgreSQL artifact cache used by command-line wrappers.
	ArtifactCacheEnv = "TESTPOSTGRES_ARTIFACT_CACHE"

	rootMarkerName = ".testpostgres-owned-root"
	rootMagic      = "TESTPOSTGRES_OWNED_ROOT_V1"
	defaultStartup = 30 * time.Second
	defaultStop    = 10 * time.Second
	maxPortTries   = 8
)

// RunnerConfig configures one disposable PostgreSQL test suite invocation.
type RunnerConfig struct {
	// DatabaseURL selects an externally managed PostgreSQL server when set.
	DatabaseURL string
	// CacheDir is the verified bundle cache used by owned-server mode.
	CacheDir string
	// TempParent is the private or sticky directory for owned runtime roots.
	TempParent string
	// Artifact optionally overrides the current platform's pinned manifest entry.
	Artifact Artifact
	// Child is the executable and arguments run against the selected server.
	Child []string
	// ChildEnv contains additional name=value entries for the child.
	ChildEnv []string
	// Startup bounds initialization and readiness.
	Startup time.Duration
	// Stop bounds graceful and forced shutdown.
	Stop time.Duration
}

// Run executes the configured child command against either the supplied
// external PostgreSQL URL or one private, loopback-only PostgreSQL server.
func Run(ctx context.Context, cfg RunnerConfig) (runErr error) {
	ctx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	if len(cfg.Child) == 0 || strings.TrimSpace(cfg.Child[0]) == "" {
		return errors.New("test runner child command is required")
	}
	if cfg.Startup <= 0 {
		cfg.Startup = defaultStartup
	}
	if cfg.Stop <= 0 {
		cfg.Stop = defaultStop
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		cfg.DatabaseURL = strings.TrimSpace(os.Getenv(DatabaseURLEnv))
	}
	if cfg.DatabaseURL != "" {
		if err := ValidateExternalDatabase(ctx, cfg.DatabaseURL); err != nil {
			return err
		}
		return runChild(ctx, cfg.Child, appendEnv(append(cfg.ChildEnv, DatabaseURLEnv+"="+cfg.DatabaseURL)...), cfg.Stop)
	}
	if cfg.CacheDir == "" {
		cfg.CacheDir = DefaultArtifactCache()
	}
	if cfg.CacheDir == "" {
		return fmt.Errorf("test artifact cache is required when %s is absent", DatabaseURLEnv)
	}
	artifact := cfg.Artifact
	if artifact.URL == "" {
		var err error
		artifact, err = CurrentArtifact()
		if err != nil {
			return err
		}
	}
	archive, err := VerifiedCachedArtifact(cfg.CacheDir, artifact)
	if err != nil {
		return fmt.Errorf("PostgreSQL test artifact is unavailable offline: %w; run the explicit prefetch command first or set %s", err, DatabaseURLEnv)
	}
	parent := cfg.TempParent
	if parent == "" {
		parent = os.TempDir()
	}
	if os.Geteuid() == 0 {
		return fmt.Errorf("owned PostgreSQL test mode refuses root execution; set %s to use an external server", DatabaseURLEnv)
	}
	root, nonce, err := createOwnedRoot(parent)
	if err != nil {
		return err
	}
	defer func() {
		if err := RemoveOwnedRoot(root, nonce); runErr == nil && err != nil {
			runErr = fmt.Errorf("cleaning owned PostgreSQL root: %w", err)
		}
	}()
	bundle := filepath.Join(root, "bundle")
	if err := ExtractArchive(ctx, archive, bundle); err != nil {
		return fmt.Errorf("extracting PostgreSQL test artifact: %w", err)
	}
	binDir := filepath.Join(bundle, "bin")
	initdb := executable(binDir, "initdb")
	postgres := executable(binDir, "postgres")
	if initdb == "" || postgres == "" {
		return errors.New("verified PostgreSQL artifact has no initdb and postgres executables")
	}
	return runOwnedServer(ctx, cfg, root, nonce, initdb, postgres)
}

// ValidateExternalDatabase verifies the external handoff URL and the server's
// version/encoding without logging credentials or starting a local process.
func ValidateExternalDatabase(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User == nil {
		return fmt.Errorf("%s must be a PostgreSQL URL with credentials", DatabaseURLEnv)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return fmt.Errorf("external test database scheme %q is not PostgreSQL", u.Scheme)
	}
	if u.Fragment != "" {
		return errors.New("external test database URL must not contain a fragment")
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	db, err := sql.Open("pgx", rawURL)
	if err != nil {
		return fmt.Errorf("opening external PostgreSQL test database: %w", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("pinging external PostgreSQL test database: %w", err)
	}
	var versionNum, encoding string
	if err := db.QueryRowContext(pingCtx, "SHOW server_version_num").Scan(&versionNum); err != nil {
		return fmt.Errorf("reading external PostgreSQL version: %w", err)
	}
	if !strings.HasPrefix(versionNum, "18") {
		return fmt.Errorf("external PostgreSQL server version %s is unsupported; PostgreSQL 18 is required", versionNum)
	}
	if err := db.QueryRowContext(pingCtx, "SHOW server_encoding").Scan(&encoding); err != nil {
		return fmt.Errorf("reading external PostgreSQL encoding: %w", err)
	}
	if !strings.EqualFold(encoding, "UTF8") {
		return fmt.Errorf("external PostgreSQL encoding %q is unsupported; UTF8 is required", encoding)
	}
	return nil
}

func createOwnedRoot(parent string) (string, string, error) {
	if parent == "" {
		return "", "", errors.New("temporary parent is required")
	}
	parent, err := filepath.Abs(parent)
	if err != nil {
		return "", "", fmt.Errorf("resolving temporary parent: %w", err)
	}
	st, err := os.Stat(parent)
	if err != nil {
		return "", "", fmt.Errorf("checking temporary parent: %w", err)
	}
	if !st.IsDir() || (st.Mode()&0o022 != 0 && st.Mode()&os.ModeSticky == 0) {
		return "", "", errors.New("temporary parent must be private or a sticky temporary directory")
	}
	root, err := os.MkdirTemp(parent, ".testpostgres-test-postgres-*")
	if err != nil {
		return "", "", fmt.Errorf("creating private PostgreSQL root: %w", err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return "", "", fmt.Errorf("protecting private PostgreSQL root: %w", err)
	}
	nonce, err := randomToken(32)
	if err != nil {
		_ = os.RemoveAll(root)
		return "", "", err
	}
	marker := filepath.Join(root, rootMarkerName)
	content := rootMagic + "\n" + root + "\n" + nonce + "\n"
	if err := os.WriteFile(marker, []byte(content), 0o600); err != nil {
		_ = os.RemoveAll(root)
		return "", "", fmt.Errorf("writing ownership marker: %w", err)
	}
	return root, nonce, nil
}

// RemoveOwnedRoot removes only a root created by createOwnedRoot with its
// process-local nonce. Empty, root, symlinked, unmarked, and mismatched paths
// are refused before any recursive operation.
func RemoveOwnedRoot(root, nonce string) error {
	if root == "" || nonce == "" {
		return errors.New("owned cleanup requires a root and nonce")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolving owned root: %w", err)
	}
	if absolute == string(filepath.Separator) || absolute == filepath.Dir(absolute) || absolute == "." {
		return errors.New("refusing to remove a filesystem root")
	}
	st, err := os.Lstat(absolute)
	if err != nil {
		return fmt.Errorf("checking owned root: %w", err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return errors.New("refusing non-directory or symlink cleanup root")
	}
	content, err := os.ReadFile(filepath.Join(absolute, rootMarkerName))
	if err != nil {
		return errors.New("refusing unmarked cleanup root")
	}
	expected := rootMagic + "\n" + absolute + "\n" + nonce + "\n"
	if string(content) != expected {
		return errors.New("refusing cleanup root with a mismatched ownership marker")
	}
	if err := os.RemoveAll(absolute); err != nil {
		return fmt.Errorf("removing owned PostgreSQL root: %w", err)
	}
	return nil
}

func runOwnedServer(ctx context.Context, cfg RunnerConfig, root, _, initdb, postgres string) (runErr error) {
	dataDir := filepath.Join(root, "data")
	user, err := randomIdentifier("testpostgres_")
	if err != nil {
		return err
	}
	password, err := randomToken(24)
	if err != nil {
		return err
	}
	passwordFile := filepath.Join(root, "password")
	if err := os.WriteFile(passwordFile, []byte(password+"\n"), 0o600); err != nil {
		return fmt.Errorf("writing private PostgreSQL password file: %w", err)
	}
	initCtx, cancel := context.WithTimeout(ctx, cfg.Startup)
	defer cancel()
	if err := runTool(initCtx, initdb, "-D", dataDir, "--username", user, "--pwfile", passwordFile, "--auth-host", "scram-sha-256", "--auth-local", "trust", "--encoding", "UTF8", "--locale", "C", "--no-sync"); err != nil {
		return fmt.Errorf("initializing PostgreSQL: %w", err)
	}
	hba := "local all all trust\nhost all all 127.0.0.1/32 scram-sha-256\nhost all all ::1/128 scram-sha-256\n"
	if err := os.WriteFile(filepath.Join(dataDir, "pg_hba.conf"), []byte(hba), 0o600); err != nil {
		return fmt.Errorf("writing PostgreSQL host policy: %w", err)
	}
	if err := os.Mkdir(filepath.Join(root, "socket"), 0o700); err != nil {
		return fmt.Errorf("creating PostgreSQL socket directory: %w", err)
	}
	var server *exec.Cmd
	var wait <-chan error
	var port int
	var lastErr error
	for attempt := 0; attempt < maxPortTries; attempt++ {
		port, err = freeLoopbackPort()
		if err != nil {
			return err
		}
		server = exec.Command(postgres, "-D", dataDir, "-h", "127.0.0.1", "-p", fmt.Sprint(port), "-c", "listen_addresses=127.0.0.1", "-c", "unix_socket_directories="+filepath.Join(root, "socket"), "-c", "max_locks_per_transaction=256")
		server.Env = appendEnv("LC_ALL=C", "LANG=C")
		serverLog := &limitedWriter{limit: 1 << 20}
		server.Stdout = serverLog
		server.Stderr = serverLog
		if err := server.Start(); err != nil {
			lastErr = err
			continue
		}
		waitCh := make(chan error, 1)
		go func() { waitCh <- server.Wait() }()
		wait = waitCh
		readyCtx, readyCancel := context.WithTimeout(ctx, cfg.Startup)
		readyErr := waitForServer(readyCtx, port, user, password, root)
		readyCancel()
		if readyErr == nil {
			lastErr = nil
			break
		}
		lastErr = fmt.Errorf("%w: %s", readyErr, serverLog.String())
		_ = stopProcess(server, wait, cfg.Stop)
		server = nil
		wait = nil
	}
	if server == nil || lastErr != nil {
		if lastErr == nil {
			lastErr = errors.New("no PostgreSQL server process was started")
		}
		return fmt.Errorf("starting PostgreSQL: %w", lastErr)
	}
	defer func() {
		if err := stopProcess(server, wait, cfg.Stop); runErr == nil && err != nil {
			runErr = fmt.Errorf("stopping PostgreSQL: %w", err)
		}
	}()
	dsn := fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/postgres?sslmode=disable", url.PathEscape(user), url.PathEscape(password), port)
	return runChild(ctx, cfg.Child, appendEnv(append(cfg.ChildEnv, DatabaseURLEnv+"="+dsn)...), cfg.Stop)
}

func waitForServer(ctx context.Context, port int, user, password, root string) error {
	dsn := fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/postgres?sslmode=disable", url.PathEscape(user), url.PathEscape(password), port)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		err = db.PingContext(pingCtx)
		cancel()
		if err == nil {
			var version, encoding string
			if err := db.QueryRowContext(ctx, "SHOW server_version_num").Scan(&version); err != nil {
				return err
			}
			if !strings.HasPrefix(version, "18") {
				return fmt.Errorf("owned PostgreSQL reports unsupported version %s", version)
			}
			if err := db.QueryRowContext(ctx, "SHOW server_encoding").Scan(&encoding); err != nil || !strings.EqualFold(encoding, "UTF8") {
				return fmt.Errorf("owned PostgreSQL encoding is not UTF8")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func runTool(ctx context.Context, path string, args ...string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	toolLog := &limitedWriter{limit: 1 << 20}
	cmd.Stdout = toolLog
	cmd.Stderr = toolLog
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, toolLog.String())
	}
	return nil
}

func runChild(ctx context.Context, argv, extraEnv []string, stopTimeout time.Duration) error {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = appendEnv(extraEnv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting test command: %w", err)
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait() }()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	for {
		select {
		case err := <-wait:
			if err != nil {
				return fmt.Errorf("test command: %w", err)
			}
			return nil
		case sig := <-sigCh:
			_ = cmd.Process.Signal(sig)
		case <-ctx.Done():
			_ = cmd.Process.Signal(os.Interrupt)
			if err := waitWithDeadline(wait, stopTimeout); err != nil {
				_ = cmd.Process.Kill()
				_ = waitWithDeadline(wait, stopTimeout)
			}
			return fmt.Errorf("test command canceled: %w", ctx.Err())
		}
	}
}

func stopProcess(cmd *exec.Cmd, wait <-chan error, timeout time.Duration) error {
	if cmd == nil || cmd.Process == nil || wait == nil {
		return nil
	}
	_ = cmd.Process.Signal(os.Interrupt)
	if err := waitWithDeadline(wait, timeout); err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
	} else {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	if err := waitWithDeadline(wait, timeout); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func waitWithDeadline(wait <-chan error, timeout time.Duration) error {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case err := <-wait:
		return err
	case <-t.C:
		return context.DeadlineExceeded
	}
}

func freeLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocating loopback port: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return 0, fmt.Errorf("releasing loopback port: %w", err)
	}
	return port, nil
}

func executable(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if runtime.GOOS == "windows" {
		candidate += ".exe"
	}
	st, err := os.Stat(candidate)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&0o111 == 0 {
		return ""
	}
	return candidate
}

func randomToken(length int) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	result := make([]byte, length)
	for i := range result {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", fmt.Errorf("generating private test credential: %w", err)
		}
		result[i] = alphabet[n.Int64()]
	}
	return string(result), nil
}

func randomIdentifier(prefix string) (string, error) {
	token, err := randomToken(12)
	if err != nil {
		return "", err
	}
	return prefix + strings.ToLower(token), nil
}

type limitedWriter struct {
	buf   bytes.Buffer
	limit int64
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	originalLength := len(p)
	remaining := w.limit - int64(w.buf.Len())
	if remaining > 0 {
		if int64(len(p)) > remaining {
			p = p[:remaining]
		}
		_, _ = w.buf.Write(p)
	}
	return originalLength, nil
}

func (w *limitedWriter) String() string { return w.buf.String() }

func appendEnv(overrides ...string) []string {
	values := make([]string, 0, len(os.Environ())+4)
	for _, value := range os.Environ() {
		name, _, ok := strings.Cut(value, "=")
		if !ok {
			continue
		}
		remove := false
		for _, override := range overrides {
			overrideName, _, hasValue := strings.Cut(override, "=")
			if hasValue && name == overrideName {
				remove = true
			}
		}
		if !remove {
			values = append(values, value)
		}
	}
	values = append(values, overrides...)
	return values
}
