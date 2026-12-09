package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeRecordedBranchRetainsCopiedPrompts(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	first := lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "parent", "", "first copied prompt")
	second := lineageUserLine("u2", "u1", "2026-01-01T10:01:00Z", "parent", "", "second copied prompt")
	branchFirst := lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "branch", "", "first copied prompt")
	branchSecond := lineageUserLine("u2", "u1", "2026-01-01T10:01:00Z", "branch", "", "second copied prompt")
	branchOwn := lineageUserLine("u3", "u2", "2026-01-01T10:02:00Z", "branch", "", "new prompt")
	branch := lineageDerivedFromLine("branch", "branch:parent") + "\n" + branchFirst + "\n" + branchSecond + "\n" + branchOwn + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "parent.jsonl"), []byte(first+"\n"+second+"\n"), 0o600))
	path := filepath.Join(project, "branch.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(branch), 0o600))
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "parent", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 3)
	assert.Equal(t, "first copied prompt", results[0].Messages[0].Content)
	assert.Equal(t, "second copied prompt", results[0].Messages[1].Content)
	assert.Equal(t, "fork_replay", results[0].Messages[0].SourceSubtype)
	assert.Equal(t, "fork_replay", results[0].Messages[1].SourceSubtype)
	assert.Equal(t, "new prompt", results[0].Messages[2].Content)
	assert.Empty(t, results[0].Messages[2].SourceSubtype)
}
