package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestClaudeCopiedHookOutputsDoNotRaiseInteractivePeak(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	parent := `{"type":"user","uuid":"p0","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"role":"user","content":"parent prompt"}}` + "\n" +
		`{"type":"attachment","uuid":"h1","parentUuid":"p0","timestamp":"2026-01-01T10:00:10Z","sessionId":"parent","attachment":{"type":"hook_success","stdout":"first hook"}}` + "\n" +
		`{"type":"attachment","uuid":"h2","parentUuid":"h1","timestamp":"2026-01-01T10:00:20Z","sessionId":"parent","attachment":{"type":"hook_success","stdout":"second hook"}}` + "\n" +
		`{"type":"assistant","uuid":"p1","parentUuid":"h2","timestamp":"2026-01-01T10:00:30Z","sessionId":"parent","message":{"role":"assistant","content":"done"}}` + "\n"
	fork := `{"type":"attachment","uuid":"h1","parentUuid":null,"timestamp":"2026-01-01T10:00:10Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"attachment":{"type":"hook_success","stdout":"first hook"}}` + "\n" +
		`{"type":"attachment","uuid":"h2","parentUuid":"h1","timestamp":"2026-01-01T10:00:20Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"attachment":{"type":"hook_success","stdout":"second hook"}}` + "\n" +
		`{"type":"user","uuid":"f1","parentUuid":"h2","timestamp":"2026-01-01T11:00:00Z","sessionId":"fork","message":{"role":"user","content":"later prompt"}}` + "\n" +
		`{"type":"assistant","uuid":"f2","parentUuid":"f1","timestamp":"2026-01-01T11:00:30Z","sessionId":"fork","message":{"role":"assistant","content":"later response"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "parent.jsonl"), []byte(parent), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "fork.jsonl"), []byte(fork), 0o600))
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	messages := fetchMessages(t, database, "fork")
	require.Len(t, messages, 4)
	require.True(t, messages[0].IsSystem)
	require.True(t, messages[1].IsSystem)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	require.Equal(t, 1, report.InteractivePeak.Agents, "copied hook output must not start an overlapping fork interval")
}
