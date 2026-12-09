package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestClaudeLineageUpgradeActivity(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	user := func(id, session, parent, content string) string {
		return `{"type":"user","uuid":"` + id + `","parentUuid":` + parent + `,"timestamp":"2026-01-01T10:00:00Z","sessionId":"` + session + `","message":{"role":"user","content":"` + content + `"}}` + "\n"
	}
	original := user("u1", "original", "null", "original")
	fork := strings.Replace(original, `"sessionId":"original"`, `"sessionId":"fork","forkedFrom":{"sessionId":"original"}`, 1) + user("u2", "fork", `"u1"`, "new")
	helper := `{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n" + user("h1", "helper", "null", "helper")
	for name, content := range map[string]string{"original": original, "fork": fork, "helper": helper, "launcher": user("l1", "launcher", "null", "launcher")} {
		require.NoError(t, os.WriteFile(filepath.Join(project, name+".jsonl"), []byte(content), 0o600))
	}
	archive := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	engine.Close()
	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", archive)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `
        DELETE FROM session_external_parents WHERE session_id = 'helper';
        UPDATE sessions SET data_version = 214;
        UPDATE sessions SET parent_session_id = NULL, parser_parent_session_id = NULL, relationship_type = '', parser_relationship_type = NULL WHERE id IN ('fork', 'helper');
        UPDATE messages SET source_subtype = '', source_type = 'user' WHERE session_id = 'fork' AND ordinal = 0;
        PRAGMA user_version = 214;
    `)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err = db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync())
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var before int
	for _, bucket := range report.Buckets {
		before += bucket.UserMessages
	}
	assert.Equal(t, 5, before)
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, []string{"helper"}, childIDs(t, database, "launcher"))
	assert.Equal(t, []string{"fork"}, childIDs(t, database, "original"))
	messages := fetchMessages(t, database, "fork")
	require.Len(t, messages, 2)
	assert.Equal(t, "original", messages[0].Content)
	assert.Equal(t, "fork_replay", messages[0].SourceSubtype)
	report, err = database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var after int
	for _, bucket := range report.Buckets {
		after += bucket.UserMessages
	}
	assert.Equal(t, 3, after)
}
