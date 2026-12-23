package cachedir

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirIsCreatedUnderTheAppName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))
	t.Setenv("LocalAppData", home)

	dir, err := Dir()
	require.NoError(t, err)
	rel, err := filepath.Rel(home, dir)
	require.NoError(t, err)
	assert.True(t, filepath.IsLocal(rel), "%s is outside %s", dir, home)
	assert.Equal(t, "slack-mcp-server", filepath.Base(dir))
	assert.DirExists(t, dir)
}

func TestDirReportsAnUnusableCacheDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	t.Setenv("HOME", file)
	t.Setenv("XDG_CACHE_HOME", file)
	t.Setenv("LocalAppData", file)

	dir, err := Dir()
	require.Error(t, err)
	assert.Empty(t, dir)
}
