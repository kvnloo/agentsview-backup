//go:build !windows

package sync

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestProjectIdentityPathEvidence(t *testing.T) {
	e := &Engine{machine: "machine"}
	s := db.Session{ID: "session", Project: "project", Machine: "machine", Cwd: t.TempDir()}
	pw := pendingWrite{}
	obs, ok := e.projectIdentityObservationForFullParse(pw, s)
	require.True(t, ok)
	assert.True(t, obs.PathExact)
	obs, ok = e.projectIdentityObservationForWrite(pw, s)
	require.True(t, ok)
	assert.False(t, obs.PathExact)
	_, ok = e.projectIdentityObservationForFullParse(pendingWrite{sourceIdentityUnverified: true}, s)
	assert.False(t, ok)
}

func TestLocalGitIdentityExactPaths(t *testing.T) {
	spaced := filepath.Join(t.TempDir(), "repo ")
	cmd := exec.Command("git", "init", spaced)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	e := &Engine{machine: "machine"}
	d, ok := e.projectIdentityObservation(db.Session{ID: "session", Project: "project", Machine: "machine", Cwd: spaced})
	require.True(t, ok)
	assert.Equal(t, spaced, d.RootPath)
}
