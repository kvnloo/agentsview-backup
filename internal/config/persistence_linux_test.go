//go:build linux

package config

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveSettingsWriteFailurePreservesConfig(t *testing.T) {
	if dir := os.Getenv("AGENTSVIEW_TEST_CONFIG_LIMIT_DIR"); dir != "" {
		signal.Ignore(syscall.SIGXFSZ)
		require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 1024, Max: 1024}))
		cfg := Config{DataDir: dir}
		require.Error(t, cfg.SaveSettings(map[string]any{"friction_enabled": true}))
		assert.False(t, cfg.Friction.Enabled)
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, configFileName)
	before := []byte("github_token = \"" + strings.Repeat("x", 2048) + "\"\n[friction]\nenabled = false\n")
	require.NoError(t, os.WriteFile(path, before, 0o600))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSaveSettingsWriteFailurePreservesConfig$")
	cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_CONFIG_LIMIT_DIR="+dir)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestSaveSettingsPreservesConfigLinkAndMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.toml")
	require.NoError(t, os.WriteFile(target, []byte("[friction]\nenabled = false\n"), 0o640))
	require.NoError(t, os.Chmod(target, 0o640))
	link := filepath.Join(dir, configFileName)
	require.NoError(t, os.Symlink("target.toml", link))
	cfg := Config{DataDir: dir}
	require.NoError(t, cfg.SaveSettings(map[string]any{"friction_enabled": true}))
	resolved, err := os.Readlink(link)
	require.NoError(t, err)
	assert.Equal(t, "target.toml", resolved)
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	assert.True(t, readConfigFile(t, dir).Friction.Enabled)
}
