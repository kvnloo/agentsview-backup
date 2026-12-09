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
	fork := strings.Replace(original, `"sessionId":"original"`, `"sessionId":"fork"`, 1) + user("u2", "fork", `"u1"`, "new")
	helper := user("h1", "helper", "null", "helper")
	for name, content := range map[string]string{"original": original, "fork": fork, "helper": helper, "launcher": user("l1", "launcher", "null", "launcher")} {
		require.NoError(t, os.WriteFile(filepath.Join(project, name+".jsonl"), []byte(content), 0o600))
	}
	archive := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
	engine := sync.NewEngine(ctx, database, cfg)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var before int
	for _, bucket := range report.Buckets {
		before += bucket.UserMessages
	}
	assert.Equal(t, 5, before)
	engine.Close()
	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", archive)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `UPDATE sessions SET data_version=214; PRAGMA user_version=214`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	require.NoError(t, os.WriteFile(filepath.Join(project, "helper.jsonl"), []byte(`{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}`+"\n"+helper), 0o600))
	fork = strings.Replace(fork, `"sessionId":"fork"`, `"sessionId":"fork","forkedFrom":{"sessionId":"original"}`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(project, "fork.jsonl"), []byte(fork), 0o600))
	database, err = db.OpenIsolated(ctx, archive)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	assert.False(t, database.NeedsResync())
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
	assert.Less(t, report.InteractivePeak.Agents, 4)
}

func TestClaudeForkWithMissingParentAndTypedHelperPrompt(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	fork := `{"type":"user","uuid":"p1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"fork","forkedFrom":{"sessionId":"missing"},"message":{"role":"user","content":"copied"}}` + "\n" + `{"type":"user","uuid":"f1","parentUuid":"p1","timestamp":"2026-01-01T10:01:00Z","sessionId":"fork","message":{"role":"user","content":"own"}}` + "\n"
	helper := `{"type":"derived-from","v":1,"sessions":[{"id":"missing","via":"subprocess","started":"helper"}]}` + "\n" + `{"type":"user","uuid":"h1","parentUuid":null,"timestamp":"2026-01-01T10:02:00Z","sessionId":"helper","message":{"role":"user","content":"delegated"}}` + "\n" + `{"type":"user","uuid":"h2","parentUuid":"h1","timestamp":"2026-01-01T10:03:00Z","sessionId":"helper","promptSource":"typed","message":{"role":"user","content":"human follow-up"}}` + "\n"
	for name, content := range map[string]string{"fork": fork, "helper": helper} {
		require.NoError(t, os.WriteFile(filepath.Join(project, name+".jsonl"), []byte(content), 0o600))
	}
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	messages := fetchMessages(t, database, "fork")
	require.Len(t, messages, 2)
	assert.Equal(t, "copied", messages[0].Content)
	assert.Equal(t, "fork_replay", messages[0].SourceSubtype)
	found, err := database.Search(ctx, db.SearchFilter{Query: "copied"})
	require.NoError(t, err)
	require.Len(t, found.Results, 1)
	assert.Equal(t, "fork", found.Results[0].SessionID)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var users int
	for _, bucket := range report.Buckets {
		users += bucket.UserMessages
	}
	assert.Equal(t, 2, users)
}

func TestClaudeQueuedHumanSubagentActivity(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	helper := `{"type":"derived-from","v":1,"sessions":[{"id":"parent","via":"subprocess","started":"helper"}]}` + "\n" +
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"helper","message":{"role":"user","content":"delegated brief"}}` + "\n" +
		`{"type":"attachment","timestamp":"2026-01-01T10:01:00Z","promptSource":"queued","attachment":{"type":"queued_command","origin":{"kind":"human"},"prompt":"human followup"}}` + "\n" +
		`{"type":"attachment","timestamp":"2026-01-01T10:02:00Z","promptSource":"queued","attachment":{"type":"queued_command","origin":{"kind":"sdk"},"prompt":"delegated followup"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "helper.jsonl"), []byte(helper), 0o600))
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	msgs := fetchMessages(t, database, "helper")
	require.Len(t, msgs, 3)
	assert.Equal(t, "queued", msgs[1].PromptSource)
	assert.Equal(t, "queued", msgs[2].PromptSource)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var users int
	for _, bucket := range report.Buckets {
		users += bucket.UserMessages
	}
	assert.Equal(t, 1, users)
}
