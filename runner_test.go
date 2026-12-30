package testpostgres

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-openapi/testify/require"
)

// TestRemoveOwnedRoot_RequiresExactMarker verifies that cleanup refuses paths
// that are empty, arbitrary, symlinked, unmarked, or owned by another nonce.
func TestRemoveOwnedRoot_RequiresExactMarker(t *testing.T) {
	parent := t.TempDir()
	root, nonce, err := createOwnedRoot(parent)
	require.NoError(t, err)
	require.Error(t, RemoveOwnedRoot(root, "wrong"))
	_, err = os.Stat(root)
	require.NoError(t, err)
	require.Error(t, RemoveOwnedRoot("", nonce))
	require.Error(t, RemoveOwnedRoot(string(filepath.Separator), nonce))
	require.NoError(t, RemoveOwnedRoot(root, nonce))
	_, err = os.Stat(root)
	require.True(t, errors.Is(err, os.ErrNotExist))

	unmarked := filepath.Join(parent, "unmarked")
	require.NoError(t, os.Mkdir(unmarked, 0o700))
	require.Error(t, RemoveOwnedRoot(unmarked, "nonce"))

	target := filepath.Join(parent, "target")
	require.NoError(t, os.Mkdir(target, 0o700))
	link := filepath.Join(parent, "link")
	if err := os.Symlink(target, link); err == nil {
		require.Error(t, RemoveOwnedRoot(link, "nonce"))
	}
}

// TestRun_RequiresChildAndCache verifies that the runner fails before any
// process or filesystem cleanup when required configuration is absent.
func TestRun_RequiresChildAndCache(t *testing.T) {
	err := Run(context.Background(), RunnerConfig{})
	require.Error(t, err)
	_, err = ArtifactFor("unknown", "platform")
	require.Error(t, err)
}

// TestValidateExternalDatabase_RejectsNonPostgres verifies URL validation does
// not fall back to an owned server for an invalid external handoff.
func TestValidateExternalDatabase_RejectsNonPostgres(t *testing.T) {
	err := ValidateExternalDatabase(context.Background(), "https://user:password@example.test/db")
	require.Error(t, err)
}
