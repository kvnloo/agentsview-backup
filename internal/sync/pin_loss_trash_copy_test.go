package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A default-mode sync that replaces a transcript and loses a pinned message
// keeps the stored row's summary in the Trash copy, not the replacement's.
func TestSyncPathsPinLossTrashCopyKeepsStoredMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := setupSingleAgentTestEnv(t, parser.AgentClaude)
	path := env.writeSession(t, env.claudeDir, filepath.Join("proj", "pin-loss.jsonl"), testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first question", tsZero),
		testjsonl.ClaudeAssistantJSON("kept answer", tsZeroS1),
	))
	env.engine.SyncPaths([]string{path})
	before := fetchMessages(t, env.db, "pin-loss")
	require.Len(t, before, 2)
	_, err := env.db.PinMessage(ctx, "pin-loss", before[1].ID, new("keep this answer"))
	require.NoError(t, err)
	stored, err := env.db.GetSessionFull(ctx, "pin-loss")
	require.NoError(t, err)

	// An older parser version turns the next full parse into a replacement
	// that drops the pinned reply.
	require.NoError(t, env.db.SetSessionDataVersion(ctx, "pin-loss", db.CurrentDataVersion()-1))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first question", tsZero),
	)), 0o644))
	env.engine.SyncPaths([]string{path})

	active := fetchMessages(t, env.db, "pin-loss")
	require.Len(t, active, 1)
	trashed, err := env.db.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	assert.Equal(t, len(before), trashed[0].MessageCount)
	assert.Equal(t, stored.FirstMessage, trashed[0].FirstMessage)
	assert.Equal(t, stored.PeakContextTokens, trashed[0].PeakContextTokens)
	pins, err := env.db.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
}
