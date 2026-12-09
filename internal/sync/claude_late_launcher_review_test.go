package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestClaudeLateLauncherRecordLinksSubprocess(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	launcher := `{"type":"user","uuid":"p1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"launcher","message":{"role":"user","content":"launcher prompt"}}` + "\n" +
		`{"type":"assistant","uuid":"p2","parentUuid":"p1","timestamp":"2026-01-01T10:02:00Z","sessionId":"launcher","message":{"role":"assistant","content":"launcher response"}}` + "\n"
	helper := `{"type":"user","uuid":"h1","parentUuid":null,"timestamp":"2026-01-01T10:00:10Z","sessionId":"helper","message":{"role":"user","content":"delegated task"}}` + "\n"
	helperPath := filepath.Join(project, "helper.jsonl")
	require.NoError(t, os.WriteFile(filepath.Join(project, "launcher.jsonl"), []byte(launcher), 0o600))
	require.NoError(t, os.WriteFile(helperPath, []byte(helper), 0o600))
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	file, err := os.OpenFile(helperPath, os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString(`{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n" +
		`{"type":"assistant","uuid":"h2","parentUuid":"h1","timestamp":"2026-01-01T10:01:00Z","sessionId":"helper","message":{"role":"assistant","content":"done"}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	session, err := database.GetSessionFull(ctx, "helper")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, new("launcher"), session.ParentSessionID)
	assert.Equal(t, "subagent", session.RelationshipType)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	assert.Equal(t, 1, report.InteractivePeak.Agents)
}
