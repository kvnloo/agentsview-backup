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

func TestClaudeMarkedForkActivityUsesOwnSessionBounds(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	markCopied := func(line string) string {
		return strings.Replace(line, `"sessionId":"fork"`, `"sessionId":"fork","forkedFrom":{"sessionId":"parent"}`, 1)
	}
	content := strings.Join([]string{
		markCopied(`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T23:50:00Z","sessionId":"fork","message":{"content":"copied prompt"}}`),
		markCopied(`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T23:55:00Z","sessionId":"fork","message":{"id":"m1","content":[{"type":"text","text":"copied reply"}]}}`),
		markCopied(`{"type":"system","uuid":"s1","timestamp":"2026-01-01T23:58:00Z","sessionId":"fork","subtype":"compact_boundary"}`),
		`{"type":"system","timestamp":"2026-01-02T00:01:00Z","subtype":"compact_boundary"}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-01-02T00:02:00Z","sessionId":"fork","message":{"content":"own prompt"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-01-02T00:03:00Z","sessionId":"fork","message":{"id":"m2","content":[{"type":"text","text":"own reply"}]}}`,
		`{"type":"system","timestamp":"2026-01-02T00:10:00Z","subtype":"compact_boundary"}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "fork.jsonl"), []byte(content), 0o600))
	// A second fork that has written nothing of its own yet.
	idle := markCopied(`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T23:50:00Z","sessionId":"fork","message":{"content":"copied prompt"}}`) + "\n"
	idle = strings.Replace(idle, `"sessionId":"fork"`, `"sessionId":"idle"`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(project, "idle.jsonl"), []byte(idle), 0o600))

	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)

	fork, err := database.GetSession(ctx, "fork")
	require.NoError(t, err)
	require.NotNil(t, fork)
	require.NotNil(t, fork.StartedAt)
	require.NotNil(t, fork.EndedAt)
	assert.Equal(t, "2026-01-02T00:01:00Z", *fork.StartedAt)
	assert.Equal(t, "2026-01-02T00:10:00Z", *fork.EndedAt)

	queryForDay := func(date string) activity.Query {
		query, err := activity.ResolveQuery(activity.QueryInput{
			Preset: "day", Date: date, Timezone: "UTC",
		}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		return query
	}
	early, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, queryForDay("2026-01-01"))
	require.NoError(t, err)
	assert.Zero(t, early.Totals.Sessions)
	assert.Zero(t, early.Totals.InteractiveSessions)

	ownDay, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, queryForDay("2026-01-02"))
	require.NoError(t, err)
	assert.Equal(t, 1, ownDay.Totals.Sessions)
	assert.Equal(t, 1, ownDay.Totals.InteractiveSessions)
	assert.Equal(t, 1, ownDay.Buckets[0].UserMessages)
}
