// Package testpostgres provides a disposable PostgreSQL test runner and the
// pinned artifact handling it uses. It is intended for test tooling, not for
// production database management.
package testpostgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// PostgreSQLVersion is the test fixture version. Production is expected to
	// use the current PostgreSQL 18 patch, not this test bundle.
	PostgreSQLVersion = "18.4.0"
	defaultMaxArchive = int64(64 << 20)
	lockWait          = 100 * time.Millisecond
	lockStaleAfter    = 15 * time.Minute
)

// Artifact identifies one immutable, verified PostgreSQL test bundle.
type Artifact struct {
	// OS is the Go operating-system identifier accepted by this manifest.
	OS string
	// Arch is the Go architecture identifier accepted by this manifest.
	Arch string
	// URL is the immutable HTTPS source URL for the bundle.
	URL string
	// SHA256 is the expected lowercase SHA-256 digest of the archive.
	SHA256 string
	// MaxCompressedBytes bounds bytes retained from the remote response.
	MaxCompressedBytes int64
	// Provenance identifies the upstream bundle and publication source.
	Provenance string
	// LicenseNotice identifies the notice inventory for the bundle contents.
	LicenseNotice string
}

var artifacts = map[string]Artifact{
	"darwin/amd64": {
		OS: "darwin", Arch: "amd64", URL: "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-darwin-amd64/18.4.0/embedded-postgres-binaries-darwin-amd64-18.4.0.jar",
		SHA256: "68381ed1488edd337345c6c4bc6ae0c823832a4dd7af8b04656ee5c218c291b5", MaxCompressedBytes: defaultMaxArchive,
		Provenance: "io.zonky.test.postgres embedded-postgres-binaries-darwin-amd64 18.4.0; Maven Central", LicenseNotice: "Zonky PostgreSQL binary notice (bundle contents; see NOTICE.md)",
	},
	"darwin/arm64": {
		OS: "darwin", Arch: "arm64", URL: "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-darwin-arm64v8/18.4.0/embedded-postgres-binaries-darwin-arm64v8-18.4.0.jar",
		SHA256: "ab698c4486a795d2aa8a158b3a41e1201a77e7ff72a6255094cd5900080853c2", MaxCompressedBytes: defaultMaxArchive,
		Provenance: "io.zonky.test.postgres embedded-postgres-binaries-darwin-arm64v8 18.4.0; Maven Central", LicenseNotice: "Zonky PostgreSQL binary notice (bundle contents; see NOTICE.md)",
	},
	"linux/amd64": {
		OS: "linux", Arch: "amd64", URL: "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-linux-amd64/18.4.0/embedded-postgres-binaries-linux-amd64-18.4.0.jar",
		SHA256: "401d4e69baba9072d3772607710df0d47b39a7632c6b01b2a5f5d85a9514e212", MaxCompressedBytes: defaultMaxArchive,
		Provenance: "io.zonky.test.postgres embedded-postgres-binaries-linux-amd64 18.4.0; Maven Central", LicenseNotice: "Zonky PostgreSQL binary notice (bundle contents; see NOTICE.md)",
	},
	"linux/arm64": {
		OS: "linux", Arch: "arm64", URL: "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-linux-arm64v8/18.4.0/embedded-postgres-binaries-linux-arm64v8-18.4.0.jar",
		SHA256: "a9ec284923b9a7d2db41509bfb88c3d0eeb9f4aa5e2b29ea0aac5e8dbaf4c335", MaxCompressedBytes: defaultMaxArchive,
		Provenance: "io.zonky.test.postgres embedded-postgres-binaries-linux-arm64v8 18.4.0; Maven Central", LicenseNotice: "Zonky PostgreSQL binary notice (bundle contents; see NOTICE.md)",
	},
	"windows/amd64": {
		OS: "windows", Arch: "amd64", URL: "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-windows-amd64/18.4.0/embedded-postgres-binaries-windows-amd64-18.4.0.jar",
		SHA256: "1f71b4d67eeee94034ffbea7a9fae68ab34ff1e31ac01837acb6f56984350ece", MaxCompressedBytes: defaultMaxArchive,
		Provenance: "io.zonky.test.postgres embedded-postgres-binaries-windows-amd64 18.4.0; Maven Central", LicenseNotice: "Zonky PostgreSQL binary notice (bundle contents; see NOTICE.md)",
	},
}

// ArtifactFor returns the pinned bundle for an explicitly supported platform.
func ArtifactFor(goos, goarch string) (Artifact, error) {
	a, ok := artifacts[goos+"/"+goarch]
	if !ok {
		return Artifact{}, fmt.Errorf("PostgreSQL %s is unsupported on %s/%s; use %s", PostgreSQLVersion, goos, goarch, DatabaseURLEnv)
	}
	return a, nil
}

// CurrentArtifact returns the pinned bundle for the current process platform.
func CurrentArtifact() (Artifact, error) { return ArtifactFor(runtime.GOOS, runtime.GOARCH) }

// DefaultArtifactCache returns the conventional cache directory. An explicit
// TESTPOSTGRES_ARTIFACT_CACHE value takes precedence; otherwise the user's
// operating-system cache directory is used.
func DefaultArtifactCache() string {
	if value := strings.TrimSpace(os.Getenv(ArtifactCacheEnv)); value != "" {
		return value
	}
	if value, err := os.UserCacheDir(); err == nil {
		return filepath.Join(value, "testpostgres", "postgres-"+PostgreSQLVersion)
	}
	return ""
}

// PrefetchOptions controls an explicit, network-enabled artifact prefetch.
type PrefetchOptions struct {
	// CacheDir is the private directory in which verified archives are stored.
	CacheDir string
	// Client optionally supplies a context-aware HTTP client for testing.
	Client *http.Client
	// Artifact is the exact manifest entry to acquire.
	Artifact Artifact
}

// Prefetch downloads and verifies one pinned artifact and returns its cache path.
// It is the only code path allowed to use the network; normal tests use the
// already verified cache and fail with an offline instruction when it is absent.
func Prefetch(ctx context.Context, opts PrefetchOptions) (string, error) {
	if opts.CacheDir == "" {
		return "", errors.New("artifact cache directory is required")
	}
	if err := validateArtifact(opts.Artifact); err != nil {
		return "", err
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	// A caller-supplied client must not weaken the manifest's redirect policy.
	clientCopy := *client
	clientCopy.CheckRedirect = rejectRedirect
	client = &clientCopy
	if err := os.MkdirAll(opts.CacheDir, 0o700); err != nil {
		return "", fmt.Errorf("creating artifact cache: %w", err)
	}
	cachePath := filepath.Join(opts.CacheDir, cacheName(opts.Artifact))
	unlock, err := acquireLock(ctx, cachePath+".lock")
	if err != nil {
		return "", err
	}
	defer func() { _ = unlock() }()

	if err := verifyFile(cachePath, opts.Artifact); err == nil {
		return cachePath, nil
	}
	if err := fetchChecksum(ctx, client, opts.Artifact); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(opts.CacheDir, ".testpostgres-download-*")
	if err != nil {
		return "", fmt.Errorf("creating download temporary file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = tmp.Close(); _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("protecting download: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.Artifact.URL, nil)
	if err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("creating artifact request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("downloading pinned PostgreSQL artifact: %w", err)
	}
	if resp.Body == nil {
		return "", errors.New("artifact response has no body")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("artifact download returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > opts.Artifact.MaxCompressedBytes {
		return "", fmt.Errorf("artifact is larger than configured limit (%d bytes)", opts.Artifact.MaxCompressedBytes)
	}
	h := sha256.New()
	written, err := io.Copy(tmp, io.LimitReader(io.TeeReader(resp.Body, h), opts.Artifact.MaxCompressedBytes+1))
	if err != nil {
		return "", fmt.Errorf("saving artifact: %w", err)
	}
	if written > opts.Artifact.MaxCompressedBytes {
		return "", fmt.Errorf("artifact exceeds configured limit (%d bytes)", opts.Artifact.MaxCompressedBytes)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("closing downloaded artifact: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(opts.Artifact.SHA256) {
		return "", fmt.Errorf("artifact digest mismatch: got %s", got)
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		return "", fmt.Errorf("publishing verified artifact: %w", err)
	}
	if err := verifyFile(cachePath, opts.Artifact); err != nil {
		return "", fmt.Errorf("rechecking published artifact: %w", err)
	}
	return cachePath, nil
}

func validateArtifact(a Artifact) error {
	if a.OS == "" || a.Arch == "" || a.URL == "" || a.Provenance == "" || a.LicenseNotice == "" {
		return errors.New("artifact manifest entry is incomplete")
	}
	u, err := url.Parse(a.URL)
	if err != nil || u.Scheme != "https" || (u.Hostname() != "repo1.maven.org" && u.Hostname() != "repo.maven.apache.org") {
		return errors.New("artifact manifest URL is not an approved HTTPS Maven source")
	}
	if len(a.SHA256) != sha256.Size*2 {
		return errors.New("artifact manifest has an invalid SHA-256 digest")
	}
	if _, err := hex.DecodeString(a.SHA256); err != nil {
		return fmt.Errorf("artifact manifest digest: %w", err)
	}
	if a.MaxCompressedBytes <= 0 {
		return errors.New("artifact manifest has no compressed-size bound")
	}
	return nil
}

func cacheName(a Artifact) string {
	return fmt.Sprintf("postgres-%s-%s-%s.jar", a.OS, a.Arch, PostgreSQLVersion)
}

// VerifiedCachedArtifact verifies that artifact exists in cacheDir and returns
// its path. Normal test and development commands use it offline; only Prefetch
// may access the network.
func VerifiedCachedArtifact(cacheDir string, artifact Artifact) (string, error) {
	if err := validateArtifact(artifact); err != nil {
		return "", err
	}
	path := filepath.Join(cacheDir, cacheName(artifact))
	if err := verifyFile(path, artifact); err != nil {
		return "", fmt.Errorf("verifying %s: %w", path, err)
	}
	return path, nil
}

func verifyFile(path string, a Artifact) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > a.MaxCompressedBytes {
		return errors.New("cached artifact is not a bounded regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, a.MaxCompressedBytes+1)); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(a.SHA256) {
		return errors.New("cached artifact digest mismatch")
	}
	return nil
}

func fetchChecksum(ctx context.Context, client *http.Client, a Artifact) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL+".sha256", nil)
	if err != nil {
		return fmt.Errorf("creating checksum request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetching pinned artifact checksum: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pinned artifact checksum returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return fmt.Errorf("reading pinned artifact checksum: %w", err)
	}
	fields := strings.Fields(string(body))
	if len(fields) == 0 || !strings.EqualFold(fields[0], a.SHA256) {
		return errors.New("remote artifact checksum does not match the pinned manifest")
	}
	return nil
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error {
	return errors.New("redirects are not allowed for artifact acquisition")
}

func acquireLock(ctx context.Context, path string) (func() error, error) {
	for {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			if _, writeErr := fmt.Fprintf(f, "%d\n", os.Getpid()); writeErr != nil {
				_ = f.Close()
				_ = os.Remove(path)
				return nil, fmt.Errorf("writing artifact lock: %w", writeErr)
			}
			if closeErr := f.Close(); closeErr != nil {
				_ = os.Remove(path)
				return nil, fmt.Errorf("closing artifact lock: %w", closeErr)
			}
			return func() error { return os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("creating artifact lock: %w", err)
		}
		if st, statErr := os.Stat(path); statErr == nil && time.Since(st.ModTime()) > lockStaleAfter {
			_ = os.Remove(path)
			continue
		}
		t := time.NewTimer(lockWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("waiting for artifact lock: %w", ctx.Err())
		case <-t.C:
		}
	}
}
