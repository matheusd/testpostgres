package testpostgres

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-openapi/testify/require"
)

// TestArtifactFor_Manifest verifies that every supported platform has one
// complete, independently pinned PostgreSQL artifact entry.
func TestArtifactFor_Manifest(t *testing.T) {
	for platform, artifact := range artifacts {
		t.Run(platform, func(t *testing.T) {
			require.NoError(t, validateArtifact(artifact))
			require.Contains(t, artifact.URL, "/"+PostgreSQLVersion+"/")
		})
	}
	_, err := ArtifactFor("plan9", "amd64")
	require.Error(t, err)
}

// TestPrefetch_RejectsBadChecksum verifies that an untrusted checksum or
// archive never becomes a cache entry.
func TestPrefetch_RejectsBadChecksum(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("not a PostgreSQL archive")
	digest := sha256.Sum256(payload)
	artifact := Artifact{OS: "test", Arch: "test", URL: "https://repo1.maven.org/test.jar", SHA256: hex.EncodeToString(digest[:]), MaxCompressedBytes: 1024, Provenance: "fixture", LicenseNotice: "fixture"}
	var checksumRequests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		checksumRequests.Add(1)
		body := io.NopCloser(strings.NewReader("0000000000000000000000000000000000000000000000000000000000000000\n"))
		return &http.Response{StatusCode: http.StatusOK, Body: body, Header: make(http.Header), Request: req}, nil
	})}
	_, err := Prefetch(context.Background(), PrefetchOptions{CacheDir: dir, Artifact: artifact, Client: client})
	require.Error(t, err)
	require.Equal(t, int32(1), checksumRequests.Load())
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasSuffix(entry.Name(), ".jar"))
	}
}

// TestPrefetch_VerifiesCachedBytes verifies that a poisoned cache is rejected
// rather than executed or silently reused.
func TestPrefetch_VerifiesCachedBytes(t *testing.T) {
	dir := t.TempDir()
	artifact := Artifact{OS: "test", Arch: "test", URL: "https://repo1.maven.org/test.jar", SHA256: strings.Repeat("a", 64), MaxCompressedBytes: 1024, Provenance: "fixture", LicenseNotice: "fixture"}
	path := filepath.Join(dir, cacheName(artifact))
	require.NoError(t, os.WriteFile(path, []byte("poison"), 0o600))
	_, err := VerifiedCachedArtifact(dir, artifact)
	require.Error(t, err)
}

// TestExtractArchive_RejectsTraversal verifies that malicious archive names
// cannot escape the staging root and that destination publication is atomic.
func TestExtractArchive_RejectsTraversal(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "bad.jar")
	file, err := os.Create(archivePath)
	require.NoError(t, err)
	zw := zip.NewWriter(file)
	entry, err := zw.Create("../../outside")
	require.NoError(t, err)
	_, err = entry.Write([]byte("no"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, file.Close())
	destination := filepath.Join(t.TempDir(), "bundle")
	require.Error(t, ExtractArchive(context.Background(), archivePath, destination))
	_, err = os.Stat(destination)
	require.True(t, errors.Is(err, os.ErrNotExist))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
