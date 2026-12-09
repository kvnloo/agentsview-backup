package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestClaudeUnknownLineageVersionStillImportsTranscript(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	transcript := `{"type":"derived-from","v":2,"sessions":[{"id":"other","via":"fork"}]}` + "\n" +
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"selected","message":{"role":"user","content":"my prompt"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:01Z","sessionId":"selected","message":{"role":"assistant","content":"the response"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "selected.jsonl"), []byte(transcript), 0o600))
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	messages := fetchMessages(t, database, "selected")
	require.Len(t, messages, 2)
	require.Equal(t, "my prompt", messages[0].Content)
	require.Equal(t, "the response", messages[1].Content)
}
