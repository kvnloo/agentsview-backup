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

func TestClaudeRecordedBranchSearchAndActivity(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	parent := `{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"role":"user","content":"copied first"}}` + "\n" +
		`{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2026-01-01T10:01:00Z","sessionId":"parent","message":{"role":"user","content":"copied second"}}` + "\n"
	branch := `{"type":"derived-from","v":1,"sessions":[{"id":"parent","via":"branch"}]}` + "\n" +
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"branch","message":{"role":"user","content":"copied first"}}` + "\n" +
		`{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2026-01-01T10:01:00Z","sessionId":"branch","message":{"role":"user","content":"copied second"}}` + "\n" +
		`{"type":"user","uuid":"u3","parentUuid":"u2","timestamp":"2026-01-01T10:02:00Z","sessionId":"branch","message":{"role":"user","content":"new prompt"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "parent.jsonl"), []byte(parent), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "branch.jsonl"), []byte(branch), 0o600))
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	page, err := database.SearchContent(ctx, db.ContentSearchFilter{Pattern: "copied", SessionID: "branch", Sources: []string{"messages"}, ExcludeSystem: true, IncludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 2)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var users int
	for _, bucket := range report.Buckets {
		users += bucket.UserMessages
	}
	require.Equal(t, 3, users)
}
