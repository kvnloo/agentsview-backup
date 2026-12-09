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

func TestClaudeHumanSDKFollowupInSubprocess(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	for name, content := range map[string]string{
		"helper": `{"type":"derived-from","v":1,"sessions":[{"id":"parent","via":"subprocess","started":"helper"}]}` + "\n" + `{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"helper","turnOrigin":"sdk","promptSource":"sdk","message":{"role":"user","content":"delegated brief"}}` + "\n",
		"parent": `{"type":"user","uuid":"p1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"role":"user","content":"parent prompt"}}` + "\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(project, name+".jsonl"), []byte(content), 0o600))
	}
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	f, err := os.OpenFile(filepath.Join(project, "helper.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2026-01-01T10:01:00Z","sessionId":"helper","turnOrigin":"human","origin":{"kind":"human"},"promptSource":"sdk","message":{"role":"user","content":"human followup"}}` + "\n" + `{"type":"assistant","uuid":"a1","parentUuid":"u2","timestamp":"2026-01-01T10:02:00Z","sessionId":"helper","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}` + "\n" + `{"type":"attachment","timestamp":"2026-01-01T10:03:00Z","promptSource":"queued","attachment":{"type":"queued_command","origin":{"kind":"human"},"prompt":"queued human"}}` + "\n" + `{"type":"attachment","timestamp":"2026-01-01T10:04:00Z","promptSource":"queued","attachment":{"type":"queued_command","origin":{"kind":"sdk"},"prompt":"queued agent"}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	helper, err := database.GetSession(ctx, "helper")
	require.NoError(t, err)
	require.Equal(t, "subagent", helper.RelationshipType)
	messages := fetchMessages(t, database, "helper")
	require.Equal(t, "human_prompt", messages[1].SourceSubtype)
	require.Equal(t, "sdk", messages[1].PromptSource)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	users := 0
	for _, bucket := range report.Buckets {
		users += bucket.UserMessages
	}
	require.Equal(t, 3, users, "one interactive prompt and two human followups")
	require.Equal(t, 1, report.InteractivePeak.Agents)
	require.Equal(t, 1, report.SubagentPeak.Agents)
}

func TestClaudeIncrementalForkReplay(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	p1 := `{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"role":"user","content":"first"}}` + "\n"
	p2 := `{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2026-01-01T10:01:00Z","sessionId":"parent","message":{"role":"user","content":"second"}}` + "\n"
	child1 := `{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"message":{"role":"user","content":"first"}}` + "\n"
	child2 := `{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2026-01-01T10:01:00Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"promptSource":"typed","origin":{"kind":"human"},"message":{"role":"user","content":"second"}}` + "\n"
	fresh := `{"type":"user","uuid":"u3","parentUuid":"u2","timestamp":"2026-01-01T10:02:00Z","sessionId":"fork","message":{"role":"user","content":"new"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "parent.jsonl"), []byte(p1+p2), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "fork.jsonl"), []byte(child1), 0o600))
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	f, err := os.OpenFile(filepath.Join(project, "fork.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(child2 + fresh)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	messages := fetchMessages(t, database, "fork")
	require.Len(t, messages, 3)
	require.Equal(t, "fork_replay", messages[0].SourceSubtype)
	require.Equal(t, "fork_replay", messages[1].SourceSubtype)
	page, err := database.SearchContent(ctx, db.ContentSearchFilter{Pattern: "second", SessionID: "fork", Sources: []string{"messages"}, ExcludeSystem: true, IncludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, page.Matches, 1)
	require.Equal(t, "fork", page.Matches[0].SessionID)
	require.Equal(t, messages[1].Ordinal, page.Matches[0].Ordinal)
	require.Equal(t, "second", page.Matches[0].Snippet)
	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	users := 0
	for _, bucket := range report.Buckets {
		users += bucket.UserMessages
	}
	require.Equal(t, 3, users)
}

func TestClaudeCopiedSystemRowsDoNotRaiseInteractivePeak(t *testing.T) {
	for _, kind := range []string{"notification", "hook"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.MkdirAll(project, 0o700))
			var parent, fork string
			if kind == "notification" {
				parent = `{"type":"user","uuid":"p0","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"role":"user","content":"parent prompt"}}` + "\n" +
					`{"type":"user","uuid":"p1","parentUuid":"p0","timestamp":"2026-01-01T10:00:10Z","sessionId":"parent","message":{"role":"user","content":"<task-notification>first</task-notification>"}}` + "\n" +
					`{"type":"user","uuid":"p2","parentUuid":"p1","timestamp":"2026-01-01T10:00:20Z","sessionId":"parent","message":{"role":"user","content":"<task-notification>second</task-notification>"}}` + "\n" +
					`{"type":"assistant","uuid":"p3","parentUuid":"p2","timestamp":"2026-01-01T10:00:30Z","sessionId":"parent","message":{"role":"assistant","content":"done"}}` + "\n"
				fork = `{"type":"user","uuid":"p1","parentUuid":null,"timestamp":"2026-01-01T10:00:10Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"message":{"role":"user","content":"<task-notification>first</task-notification>"}}` + "\n" +
					`{"type":"user","uuid":"p2","parentUuid":"p1","timestamp":"2026-01-01T10:00:20Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"message":{"role":"user","content":"<task-notification>second</task-notification>"}}` + "\n" +
					`{"type":"user","uuid":"f1","parentUuid":"p2","timestamp":"2026-01-01T11:00:00Z","sessionId":"fork","message":{"role":"user","content":"later prompt"}}` + "\n" +
					`{"type":"assistant","uuid":"f2","parentUuid":"f1","timestamp":"2026-01-01T11:00:30Z","sessionId":"fork","message":{"role":"assistant","content":"later response"}}` + "\n"
			} else {
				parent = `{"type":"user","uuid":"p0","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"role":"user","content":"parent prompt"}}` + "\n" +
					`{"type":"attachment","uuid":"h1","parentUuid":"p0","timestamp":"2026-01-01T10:00:10Z","sessionId":"parent","attachment":{"type":"hook_success","stdout":"first hook"}}` + "\n" +
					`{"type":"attachment","uuid":"h2","parentUuid":"h1","timestamp":"2026-01-01T10:00:20Z","sessionId":"parent","attachment":{"type":"hook_success","stdout":"second hook"}}` + "\n" +
					`{"type":"assistant","uuid":"p1","parentUuid":"h2","timestamp":"2026-01-01T10:00:30Z","sessionId":"parent","message":{"role":"assistant","content":"done"}}` + "\n"
				fork = `{"type":"attachment","uuid":"h1","parentUuid":null,"timestamp":"2026-01-01T10:00:10Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"attachment":{"type":"hook_success","stdout":"first hook"}}` + "\n" +
					`{"type":"attachment","uuid":"h2","parentUuid":"h1","timestamp":"2026-01-01T10:00:20Z","sessionId":"fork","forkedFrom":{"sessionId":"parent"},"attachment":{"type":"hook_success","stdout":"second hook"}}` + "\n" +
					`{"type":"user","uuid":"f1","parentUuid":"h2","timestamp":"2026-01-01T11:00:00Z","sessionId":"fork","message":{"role":"user","content":"later prompt"}}` + "\n" +
					`{"type":"assistant","uuid":"f2","parentUuid":"f1","timestamp":"2026-01-01T11:00:30Z","sessionId":"fork","message":{"role":"assistant","content":"later response"}}` + "\n"
			}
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
			require.Equal(t, 1, report.InteractivePeak.Agents, "copied system rows must not start an overlapping fork interval")
		})
	}
}
