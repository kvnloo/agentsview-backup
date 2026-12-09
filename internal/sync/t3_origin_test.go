package sync

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestT3DeliverySync(t *testing.T) {
	for _, tc := range []struct {
		name      string
		duplicate int
	}{
		{"initial and appended", 0},
		{"appended duplicate", 2},
		{"appended human", 3},
	} {
		t.Run(tc.name, func(t *testing.T) { testT3HeaderlessDeliverySync(t, tc.duplicate) })
	}
}

func TestT3CodexMixedOriginsByTurn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	stateDir := filepath.Join(root, "t3", "userdata")
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	state, err := sql.Open("sqlite3", filepath.Join(stateDir, "statev2.sqlite"))
	require.NoError(t, err)
	for _, q := range []string{
		`CREATE TABLE orchestration_v2_projection_messages (message_id TEXT, role TEXT, payload_json TEXT)`,
		`CREATE TABLE orchestration_v2_projection_runs (provider_thread_id TEXT, payload_json TEXT)`,
		`CREATE TABLE orchestration_v2_projection_provider_threads (provider_thread_id TEXT, provider TEXT, payload_json TEXT)`,
		`CREATE TABLE orchestration_v2_projection_provider_turns (provider_thread_id TEXT, node_id TEXT, payload_json TEXT)`,
		`INSERT INTO orchestration_v2_projection_provider_threads VALUES ('p', 'codex', '{"nativeThreadRef":{"nativeId":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"}}')`,
		`INSERT INTO orchestration_v2_projection_messages VALUES ('agent', 'user', '{"text":"/same", "createdBy":"agent"}'), ('human', 'user', '{"text":"/same", "createdBy":"user"}'), ('duplicate', 'user', '{"text":"/duplicate", "createdBy":"agent"}')`,
		`INSERT INTO orchestration_v2_projection_runs VALUES ('p', '{"userMessageId":"agent", "rootNodeId":"node-agent"}'), ('p', '{"userMessageId":"human", "rootNodeId":"node-human"}'), ('p', '{"userMessageId":"duplicate", "rootNodeId":"node-duplicate"}')`,
		`INSERT INTO orchestration_v2_projection_provider_turns VALUES ('p', 'node-agent', '{"nativeTurnRef":{"nativeId":"turn-agent"}}'), ('p', 'node-human', '{"nativeTurnRef":{"nativeId":"turn-human"}}'), ('p', 'node-duplicate', '{"nativeTurnRef":{"nativeId":"turn-duplicate"}}')`,
	} {
		_, err := state.ExecContext(t.Context(), q)
		require.NoError(t, err)
	}
	require.NoError(t, state.Close())
	sourceDir := filepath.Join(root, "source", "2026", "01", "01")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	lines := `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa","cwd":"/workspace/example","history_mode":"paginated"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:01Z","type":"turn_context","payload":{"turn_id":"turn-agent"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/same"}]}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:03Z","type":"turn_context","payload":{"turn_id":"turn-human"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:04Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/same"}]}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:05Z","type":"turn_context","payload":{"turn_id":"turn-duplicate"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:06Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/duplicate"}]}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:07Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/duplicate"}]}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:08Z","type":"turn_context","payload":{"turn_id":"unknown"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:09Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/duplicate"}]}}` + "\n"
	path := filepath.Join(sourceDir, "rollout-2026-01-01T10-00-00-aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa_bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(lines), 0o600))
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {filepath.Join(root, "source")}}, Machine: "local"})
	engine.homeDir = root
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	messages, err := archive.GetAllMessages(t.Context(), "codex:aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa_bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb")
	require.NoError(t, err)
	require.Len(t, messages, 5)
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, messages[0].SourceSubtype)
	for _, message := range messages[1:] {
		assert.Empty(t, message.SourceSubtype)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(`{"timestamp":"2026-01-01T10:00:10Z","type":"turn_context","payload":{"turn_id":"turn-agent"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:11Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/same"}]}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	messages, err = archive.GetAllMessages(t.Context(), "codex:aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa_bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb")
	require.NoError(t, err)
	require.Len(t, messages, 6)
	assert.Empty(t, messages[0].SourceSubtype)
	assert.Empty(t, messages[5].SourceSubtype)
}

func testT3HeaderlessDeliverySync(t *testing.T, duplicate int) {
	t.Helper()
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("T3CODE_HOME", filepath.Join(root, "custom-t3"))
			stateDir := filepath.Join(os.Getenv("T3CODE_HOME"), "userdata")
			require.NoError(t, os.MkdirAll(stateDir, 0o755))
			state, err := sql.Open("sqlite3", filepath.Join(stateDir, "statev2.sqlite"))
			require.NoError(t, err)
			for _, q := range []string{
				`CREATE TABLE orchestration_v2_projection_messages (message_id TEXT PRIMARY KEY, run_id TEXT, role TEXT, payload_json TEXT)`,
				`CREATE TABLE orchestration_v2_projection_runs (run_id TEXT PRIMARY KEY, provider_thread_id TEXT, payload_json TEXT)`,
				`CREATE TABLE orchestration_v2_projection_provider_threads (provider_thread_id TEXT PRIMARY KEY, provider TEXT, payload_json TEXT)`,
				`CREATE TABLE orchestration_v2_projection_provider_turns (provider_thread_id TEXT, node_id TEXT, payload_json TEXT)`,
			} {
				_, err := state.ExecContext(t.Context(), q)
				require.NoError(t, err)
			}
			id := "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
			payload, err := json.Marshal(map[string]any{"nativeThreadRef": map[string]string{"nativeId": id}})
			require.NoError(t, err)
			provider := string(agent)
			if agent == parser.AgentClaude {
				provider = "claudeAgent"
			}
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('p', ?, ?)`, provider, string(payload))
			require.NoError(t, err)
			for _, row := range []struct{ id, text, sender, schedule string }{
				{"a", "/agent task", "agent", ""},
				{"s", "$daily task", "user", "daily"},
				{"h", "/typed task", "user", ""},
				{"c1", "/same task", "agent", ""},
				{"c2", "/same task", "user", ""},
			} {
				payload, err := json.Marshal(map[string]string{"text": row.text, "createdBy": row.sender, "scheduledTaskId": row.schedule})
				require.NoError(t, err)
				_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages VALUES (?, ?, 'user', ?)`, row.id, row.id, string(payload))
				require.NoError(t, err)
				_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES (?, 'p', ?)`, row.id, `{"userMessageId":"`+row.id+`"}`)
				require.NoError(t, err)
			}
			require.NoError(t, state.Close())
			statePath := filepath.Join(stateDir, "statev2.sqlite")
			var lines string
			if agent == parser.AgentCodex {
				lines = `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"` + id + `","cwd":"/workspace/example"}}` + "\n"
			}
			var lineBuilder strings.Builder
			texts := []string{"/agent task", "$daily task", "/typed task", "/same task", "/same task"}
			for i, text := range texts {
				if agent == parser.AgentCodex {
					lineBuilder.WriteString(`{"timestamp":"2026-01-01T10:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n")
				} else {
					lineBuilder.WriteString(`{"type":"user","timestamp":"2026-01-01T10:00:00Z","uuid":"u` + string(rune('0'+i)) + `","sessionId":"` + id + `","message":{"role":"user","content":"` + text + `"}}` + "\n")
				}
			}
			lines += lineBuilder.String()
			sourceDir := filepath.Join(root, "source", "project")
			if agent == parser.AgentCodex {
				sourceDir = filepath.Join(root, "source", "2026", "01", "01")
			}
			require.NoError(t, os.MkdirAll(sourceDir, 0o755))
			filename := id + ".jsonl"
			if agent == parser.AgentCodex {
				filename = "rollout-2026-01-01T10-00-00-" + id + ".jsonl"
			}
			require.NoError(t, os.WriteFile(filepath.Join(sourceDir, filename), []byte(lines), 0o600))
			archive, err := db.OpenIsolated(t.Context(), filepath.Join(root, "archive.db"))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, archive.Close()) })
			engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {filepath.Join(root, "source")}}, Machine: "local", StagedCodexParseMinBytes: 1, CodexStagingDir: filepath.Join(root, "staging")})
			engine.homeDir = root
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			sessions, err := archive.ListSessions(t.Context(), db.SessionFilter{})
			require.NoError(t, err)
			require.Len(t, sessions.Sessions, 1)
			if duplicate == 2 || duplicate == 3 {
				appendedText := "/agent task"
				if duplicate == 3 {
					appendedText = "/appended human task"
					state, err := sql.Open("sqlite3", statePath)
					require.NoError(t, err)
					_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages VALUES ('human', 'human', 'user', '{"text":"/agent task","createdBy":"user"}')`)
					require.NoError(t, err)
					_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('human', 'p', '{"userMessageId":"human"}')`)
					require.NoError(t, err)
					require.NoError(t, state.Close())
				}
				f, err := os.OpenFile(filepath.Join(sourceDir, filename), os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				if agent == parser.AgentCodex {
					_, err = f.WriteString(`{"timestamp":"2026-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + appendedText + `"}]}}` + "\n")
				} else {
					_, err = f.WriteString(`{"type":"user","timestamp":"2026-01-01T10:00:01Z","uuid":"u5","parentUuid":"u4","sessionId":"` + id + `","message":{"role":"user","content":"` + appendedText + `"}}` + "\n")
				}
				require.NoError(t, err)
				require.NoError(t, f.Close())
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
				session, err := archive.GetSessionFull(t.Context(), sessions.Sessions[0].ID)
				require.NoError(t, err)
				assert.Equal(t, 5, session.UserMessageCount)
				assert.Equal(t, 1, harnessMessages(t, archive, session.ID))
				return
			}
			assert.Equal(t, 3, sessions.Sessions[0].UserMessageCount)
			assert.Equal(t, 2, harnessMessages(t, archive, sessions.Sessions[0].ID))
			state, err = sql.Open("sqlite3", filepath.Join(stateDir, "statev2.sqlite"))
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages VALUES ('next', 'next', 'user', '{"text":"/next task","createdBy":"agent"}')`)
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('next', 'p', '{"userMessageId":"next"}')`)
			require.NoError(t, err)
			require.NoError(t, state.Close())
			f, err := os.OpenFile(filepath.Join(sourceDir, filename), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			if agent == parser.AgentCodex {
				_, err = f.WriteString(`{"timestamp":"2026-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/next task"}]}}` + "\n")
			} else {
				_, err = f.WriteString(`{"type":"user","timestamp":"2026-01-01T10:00:01Z","uuid":"u5","parentUuid":"u4","sessionId":"` + id + `","message":{"role":"user","content":"/next task"}}` + "\n")
			}
			require.NoError(t, err)
			require.NoError(t, f.Close())
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			session, err := archive.GetSessionFull(t.Context(), sessions.Sessions[0].ID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 3, session.UserMessageCount)
			assert.Equal(t, 3, harnessMessages(t, archive, session.ID))
		})
	}
}

func harnessMessages(t *testing.T, archive *db.DB, id string) int {
	t.Helper()
	messages, err := archive.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	var n int
	for _, m := range messages {
		if m.SourceSubtype == parser.SourceSubtypeHarnessMessage {
			n++
		}
	}
	return n
}
