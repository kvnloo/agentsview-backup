package sync_test

import (
	"database/sql"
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

func TestClaudeLineageUpgradeActivity(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	user := func(id, session, parent, extra string) string {
		minute := map[string]string{"u1": "00", "u2": "03", "h1": "00", "h2": "04", "l1": "00", "l2": "05"}[id]
		return `{"type":"user","uuid":"` + id + `","parentUuid":` + parent + `,"timestamp":"2026-01-01T10:` + minute + `:00Z","sessionId":"` + session + `",` + extra + `"message":{"role":"user","content":"` + id + `"}}` + "\n"
	}
	for name, content := range map[string]string{
		"original": user("u1", "original", "null", "") + user("l2", "original", `"u1"`, ""),
		"fork":     user("u1", "fork", "null", `"forkedFrom":{"sessionId":"original"},`) + user("u2", "fork", `"u1"`, ""),
		"helper": `{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n" +
			user("h1", "helper", "null", `"promptSource":"sdk","origin":{"kind":"sdk"},`) + user("h2", "helper", `"h1"`, `"promptSource":"typed",`),
		"launcher": user("l1", "launcher", "null", ""),
	} {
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
		UPDATE sessions SET data_version = 216;
		UPDATE sessions SET parent_session_id = NULL, parser_parent_session_id = NULL, relationship_type = '', parser_relationship_type = NULL WHERE id IN ('fork', 'helper');
		UPDATE messages SET source_subtype = '', source_type = 'user' WHERE session_id IN ('fork', 'helper');
		PRAGMA user_version = 216;
	`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err = db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	counts := func() (users, peak int) {
		report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
		require.NoError(t, err)
		for _, bucket := range report.Buckets {
			users += bucket.UserMessages
		}
		return users, report.InteractivePeak.Agents
	}
	users, peak := counts()
	assert.Equal(t, 7, users)
	assert.Equal(t, 3, peak)
	engine = sync.NewEngine(ctx, database, cfg)
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, []string{"helper"}, childIDs(t, database, "launcher"))
	assert.Equal(t, []string{"fork"}, childIDs(t, database, "original"))
	fork, err := database.GetSession(ctx, "fork")
	require.NoError(t, err)
	assert.Equal(t, 1, fork.UserMessageCount)
	users, peak = counts()
	assert.Equal(t, 5, users, "the copied prompt and the delegated brief stop counting; the typed follow-up still does")
	assert.Equal(t, 2, peak)
}
