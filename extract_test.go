package testpostgres

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-openapi/testify/require"
	"github.com/ulikunitz/xz"
)

// TestExtractArchive_RejectsUnsafeEntries verifies absolute, duplicate,
// special-file, and directory-conflict entries are rejected before publish.
func TestExtractArchive_RejectsUnsafeEntries(t *testing.T) {
	tests := []struct {
		name string
		add  func(*zip.Writer) error
	}{
		{name: "absolute", add: func(zw *zip.Writer) error { return addZipFile(zw, "/outside", "x") }},
		{name: "duplicate", add: func(zw *zip.Writer) error {
			if err := addZipFile(zw, "same", "one"); err != nil {
				return err
			}
			return addZipFile(zw, "same", "two")
		}},
		{name: "file-directory-conflict", add: func(zw *zip.Writer) error {
			if err := addZipFile(zw, "parent", "one"); err != nil {
				return err
			}
			return addZipFile(zw, "parent/child", "two")
		}},
		{name: "symlink", add: func(zw *zip.Writer) error {
			h := &zip.FileHeader{Name: "link", Method: zip.Store}
			h.SetMode(os.ModeSymlink | 0o777)
			w, err := zw.CreateHeader(h)
			if err != nil {
				return err
			}
			_, err = w.Write([]byte("../../outside"))
			return err
		}},
		{name: "fifo", add: func(zw *zip.Writer) error {
			h := &zip.FileHeader{Name: "fifo", Method: zip.Store}
			h.SetMode(os.ModeNamedPipe | 0o600)
			_, err := zw.CreateHeader(h)
			return err
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			archivePath := writeZipFixture(t, test.add)
			destination := filepath.Join(t.TempDir(), "bundle")
			require.Error(t, ExtractArchive(context.Background(), archivePath, destination))
			_, err := os.Stat(destination)
			require.True(t, errors.Is(err, os.ErrNotExist))
		})
	}
}

// TestExtractArchive_ExtractsTXZ verifies the real JAR-with-TXZ layout used by
// the pinned Zonky artifacts and preserves executable intent without links.
func TestExtractArchive_ExtractsTXZ(t *testing.T) {
	var txz bytes.Buffer
	xw, err := xz.NewWriter(&txz)
	require.NoError(t, err)
	tw := tar.NewWriter(xw)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "bin", Typeflag: tar.TypeDir, Mode: 0o755}))
	body := []byte("postgres-fixture")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "bin/postgres", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))}))
	_, err = tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, xw.Close())

	archivePath := filepath.Join(t.TempDir(), "bundle.jar")
	file, err := os.Create(archivePath)
	require.NoError(t, err)
	zw := zip.NewWriter(file)
	entry, err := zw.Create("postgres-linux-x86_64.txz")
	require.NoError(t, err)
	_, err = entry.Write(txz.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, file.Close())

	destination := filepath.Join(t.TempDir(), "bundle")
	require.NoError(t, ExtractArchive(context.Background(), archivePath, destination))
	got, err := os.ReadFile(filepath.Join(destination, "bin/postgres"))
	require.NoError(t, err)
	require.Equal(t, body, got)
	mode, err := os.Stat(filepath.Join(destination, "bin/postgres"))
	require.NoError(t, err)
	require.NotEqual(t, 0, mode.Mode()&0o111)
}

// TestExtractArchive_TXZLinks verifies links required by PostgreSQL shared
// libraries are contained, while escaping link targets reject the whole bundle.
func TestExtractArchive_TXZLinks(t *testing.T) {
	t.Run("confined symlink", func(t *testing.T) {
		archivePath := writeTXZFixture(t, []txzFixtureEntry{
			{header: tar.Header{Name: "lib/libpq.so.5.18", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("library")},
			{header: tar.Header{Name: "lib/libpq.so.5", Typeflag: tar.TypeSymlink, Linkname: "libpq.so.5.18"}},
			{header: tar.Header{Name: "lib/libpq.so", Typeflag: tar.TypeSymlink, Linkname: "libpq.so.5"}},
		})
		destination := filepath.Join(t.TempDir(), "bundle")
		require.NoError(t, ExtractArchive(context.Background(), archivePath, destination))
		got, err := os.ReadFile(filepath.Join(destination, "lib", "libpq.so"))
		require.NoError(t, err)
		require.Equal(t, []byte("library"), got)
	})

	for _, target := range []string{"/outside", "../../outside"} {
		t.Run("rejects "+strings.ReplaceAll(target, "/", "_"), func(t *testing.T) {
			archivePath := writeTXZFixture(t, []txzFixtureEntry{{header: tar.Header{Name: "lib/escape", Typeflag: tar.TypeSymlink, Linkname: target}}})
			destination := filepath.Join(t.TempDir(), "bundle")
			require.Error(t, ExtractArchive(context.Background(), archivePath, destination))
			_, err := os.Lstat(destination)
			require.True(t, errors.Is(err, os.ErrNotExist))
		})
	}
}

// TestExtractionLimits_UseActualBytes verifies expanded-byte and individual
// entry limits are enforced independently of archive metadata.
func TestExtractionLimits_UseActualBytes(t *testing.T) {
	state := newExtractionState()
	require.Error(t, state.addBytes(maxExpandedBytes+1))
	require.NoError(t, state.add("small", entryFile, 1))
	require.NoError(t, state.addBytes(1))
	require.Error(t, state.add("too-large", entryFile, maxEntryBytes+1))
}

// TestPrefetch_ConcurrentCallersShareVerifiedCache verifies that concurrent
// callers converge on one atomically published archive.
func TestPrefetch_ConcurrentCallersShareVerifiedCache(t *testing.T) {
	cache := t.TempDir()
	payload := []byte("verified archive")
	digest := sha256Hex(payload)
	artifact := Artifact{OS: "test", Arch: "concurrent", URL: "https://repo1.maven.org/test.jar", SHA256: digest, MaxCompressedBytes: 1024, Provenance: "fixture", LicenseNotice: "fixture"}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		value := payload
		if strings.HasSuffix(req.URL.Path, ".sha256") {
			value = []byte(digest + "\n")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(value)), Header: make(http.Header), Request: req}, nil
	})}
	var wg sync.WaitGroup
	paths := make([]string, 2)
	errs := make([]error, 2)
	for i := range paths {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			paths[index], errs[index] = Prefetch(context.Background(), PrefetchOptions{CacheDir: cache, Artifact: artifact, Client: client})
		}(i)
	}
	wg.Wait()
	for i := range paths {
		require.NoError(t, errs[i])
		require.Equal(t, paths[0], paths[i])
	}
}

type txzFixtureEntry struct {
	header tar.Header
	body   []byte
}

func writeTXZFixture(t *testing.T, entries []txzFixtureEntry) string {
	t.Helper()

	var txz bytes.Buffer
	xw, err := xz.NewWriter(&txz)
	require.NoError(t, err)
	tw := tar.NewWriter(xw)
	for _, entry := range entries {
		header := entry.header
		if header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA {
			header.Size = int64(len(entry.body))
		}
		require.NoError(t, tw.WriteHeader(&header))
		if len(entry.body) > 0 {
			_, err := tw.Write(entry.body)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, xw.Close())

	path := filepath.Join(t.TempDir(), "fixture.jar")
	file, err := os.Create(path)
	require.NoError(t, err)
	zw := zip.NewWriter(file)
	entry, err := zw.Create("postgres-linux-x86_64.txz")
	require.NoError(t, err)
	_, err = entry.Write(txz.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, file.Close())
	return path
}

func sha256Hex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func writeZipFixture(t *testing.T, add func(*zip.Writer) error) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.jar")
	file, err := os.Create(path)
	require.NoError(t, err)
	zw := zip.NewWriter(file)
	require.NoError(t, add(zw))
	require.NoError(t, zw.Close())
	require.NoError(t, file.Close())
	return path
}

func addZipFile(zw *zip.Writer, name, content string) error {
	entry, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = entry.Write([]byte(content))
	return err
}
