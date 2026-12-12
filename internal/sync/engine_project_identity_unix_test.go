//go:build !windows

package sync

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestLocalGitIdentityExactPathsAndWorktree(t *testing.T) {
	dir := t.TempDir()
	repo, spaced, linked := filepath.Join(dir, "repo"), filepath.Join(dir, "repo "), filepath.Join(dir, "linked")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", repo)
	git("init", spaced)
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	git("-C", repo, "worktree", "add", "-b", "linked", linked)
	for _, sub := range []string{"sub1", "sub2"} {
		require.NoError(t, os.Mkdir(filepath.Join(repo, sub), 0755))
	}
	ref := func(cwd string) (localGitIdentity, export.ProjectReference) {
		t.Helper()
		d := discoverLocalGitIdentity(cwd, func(string) bool { return true })
		require.NotEmpty(t, d.rootPath)
		selection := export.ResolveRemoteSelection(d.remotes)
		obs := export.ProjectIdentityObservation{Project: "project", Machine: "machine", RootPath: d.rootPath, RepositoryPath: d.repositoryPath, WorktreeRootPath: d.rootPath, WorktreeRelationship: d.worktreeKind, GitRemote: selection.Raw, RemoteResolution: selection.Resolution}
		r := export.ResolveProjectReferenceFromObservation(obs, export.IdentityScope{ArchiveID: "archive", ArchiveSalt: "salt"})
		require.NotNil(t, r.Identity)
		return d, r
	}
	_, a := ref(repo)
	d, b := ref(spaced)
	assert.Equal(t, spaced, d.rootPath)
	assert.NotEqual(t, a.Identity.RepositoryKey, b.Identity.RepositoryKey)
	_, s1 := ref(filepath.Join(repo, "sub1"))
	_, s2 := ref(filepath.Join(repo, "sub2"))
	assert.Equal(t, s1.Identity.RootKey, s2.Identity.RootKey)
	_, w := ref(linked)
	assert.Equal(t, a.Identity.RepositoryKey, w.Identity.RepositoryKey)
	assert.Equal(t, a.Identity.Key, w.Identity.Key)
	assert.NotEqual(t, a.Identity.RootKey, w.Identity.RootKey)
	for _, p := range []string{repo, spaced} {
		git("-C", p, "remote", "add", "origin", "https://example.com/org/repo.git")
	}
	_, a = ref(repo)
	_, b = ref(spaced)
	assert.Equal(t, a.Identity.RepositoryKey, b.Identity.RepositoryKey)
}
