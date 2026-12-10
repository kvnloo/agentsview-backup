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
	testT3HeaderlessDeliverySync(t)
}

func TestT3LateAttributionReparsesUnchangedTranscript(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	stateDir := filepath.Join(root, "t3", "userdata")
	state, statePath := newT3StateV2(t, stateDir)
	require.NoError(t, state.Close())

	const sessionID = "late-claude"
	sourceDir := filepath.Join(root, "source", "project")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	path := filepath.Join(sourceDir, sessionID+".jsonl")
	transcript := `{"type":"user","timestamp":"2026-01-01T10:00:00Z","uuid":"u1","sessionId":"late-claude","message":{"role":"user","content":"/agent task"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))

	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "source")}},
		Machine:   "local",
	})
	engine.homeDir = root
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	before, err := archive.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, 1, before.UserMessageCount)
	require.Zero(t, harnessMessages(t, archive, sessionID))

	state, err = sql.Open("sqlite3", statePath)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads
		(provider_thread_id, driver, provider_instance_id, payload_json)
		VALUES ('p', 'claudeAgent', 'claude-workspace', '{"nativeThreadRef":{"nativeId":"late-claude"}}')`)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages
		(message_id, run_id, role, payload_json)
		VALUES ('m', 'r', 'user', '{"text":"/agent task", "createdBy":"agent"}')`)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs
		(run_id, provider_thread_id, payload_json)
		VALUES ('r', 'p', '{"userMessageId":"m"}')`)
	require.NoError(t, err)
	require.NoError(t, state.Close())

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	after, err := archive.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Zero(t, after.UserMessageCount)
	assert.Equal(t, 1, harnessMessages(t, archive, sessionID))
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Synced, "unchanged T3 origin state should skip after it is recorded")
}

func TestT3CodexLateAttributionReparsesArchivedRollout(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	state, statePath := newT3StateV2(t, filepath.Join(os.Getenv("T3CODE_HOME"), "userdata"))
	require.NoError(t, state.Close())

	const (
		threadID  = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
		rolloutID = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
		sessionID = "codex:" + threadID + "_" + rolloutID
	)
	sourceDir := filepath.Join(root, "source", "2026", "01", "01")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	path := filepath.Join(sourceDir, "rollout-2026-01-01T10-00-00-"+threadID+"_"+rolloutID+".jsonl")
	transcript := `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"` + threadID + `_` + rolloutID + `","cwd":"/workspace/example","history_mode":"paginated"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/agent task"}]}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))

	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {filepath.Join(root, "source")}},
		Machine:   "local",
	})
	engine.homeDir = root
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	before, err := archive.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, 1, before.UserMessageCount)
	require.Zero(t, harnessMessages(t, archive, sessionID))

	state, err = sql.Open("sqlite3", statePath)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads
		(provider_thread_id, driver, provider_instance_id, payload_json)
		VALUES ('p', 'codex', 'custom-codex', '{"nativeThreadRef":{"nativeId":"`+threadID+`"}}')`)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages
		(message_id, role, payload_json)
		VALUES ('m', 'user', '{"text":"/agent task", "createdBy":"agent"}')`)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs
		(run_id, provider_thread_id, payload_json)
		VALUES ('r', 'p', '{"userMessageId":"m"}')`)
	require.NoError(t, err)
	require.NoError(t, state.Close())

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	after, err := archive.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Zero(t, after.UserMessageCount)
	assert.Equal(t, 1, harnessMessages(t, archive, sessionID))
	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced,
		"unchanged T3 origin state should skip after it is recorded")
}

func TestT3CodexMixedOriginsByTurn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	stateDir := filepath.Join(root, "t3", "userdata")
	state, _ := newT3StateV2(t, stateDir)
	var err error
	for _, q := range []string{
		`INSERT INTO orchestration_v2_projection_provider_threads (provider_thread_id, driver, provider_instance_id, payload_json) VALUES ('p', 'codex', 'custom-codex', '{"nativeThreadRef":{"nativeId":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"}}')`,
		`INSERT INTO orchestration_v2_projection_messages (message_id, role, payload_json) VALUES ('agent', 'user', '{"text":"/same", "createdBy":"agent"}'), ('human', 'user', '{"text":"/same", "createdBy":"user"}'), ('duplicate', 'user', '{"text":"/duplicate", "createdBy":"agent"}')`,
		`INSERT INTO orchestration_v2_projection_runs (provider_thread_id, payload_json) VALUES ('p', '{"userMessageId":"agent", "rootNodeId":"node-agent"}'), ('p', '{"userMessageId":"human", "rootNodeId":"node-human"}'), ('p', '{"userMessageId":"duplicate", "rootNodeId":"node-duplicate"}')`,
		`INSERT INTO orchestration_v2_projection_provider_turns (provider_thread_id, node_id, payload_json) VALUES ('p', 'node-agent', '{"nativeTurnRef":{"nativeId":"turn-agent"}}'), ('p', 'node-human', '{"nativeTurnRef":{"nativeId":"turn-human"}}'), ('p', 'node-duplicate', '{"nativeTurnRef":{"nativeId":"turn-duplicate"}}')`,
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
}

func TestT3AppendNeedsFullParseOnlyForManagedSessions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	state, _ := newT3StateV2(t, filepath.Join(root, "t3", "userdata"))
	_, err := state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads (provider_thread_id, driver, provider_instance_id, payload_json) VALUES ('claude', 'claudeAgent', 'claude-workspace', '{"nativeThreadRef":{"nativeId":"managed-claude"}}'), ('codex', 'codex', 'custom-codex', '{"nativeThreadRef":{"nativeId":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"}}')`)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages (message_id, run_id, role, payload_json) VALUES ('claude-message', 'claude-run', 'user', '{"text":"/old task", "createdBy":"agent"}'), ('codex-message', 'codex-run', 'user', '{"text":"/old task", "createdBy":"agent"}')`)
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs (run_id, provider_thread_id, payload_json) VALUES ('claude-run', 'claude', '{"userMessageId":"claude-message"}'), ('codex-run', 'codex', '{"userMessageId":"codex-message"}')`)
	require.NoError(t, err)
	require.NoError(t, state.Close())

	engine := &Engine{homeDir: root}
	t.Cleanup(engine.t3Origins.close)
	messages := []parser.ParsedMessage{{Role: parser.RoleUser, Content: "/next task"}}
	assert.False(t, engine.t3AppendNeedsFullParse(t.Context(), parser.AgentClaude, "unmanaged-claude", filepath.Join(root, "unmanaged-claude.jsonl"), messages))
	assert.True(t, engine.t3AppendNeedsFullParse(t.Context(), parser.AgentClaude, "managed-claude-branch", filepath.Join(root, "managed-claude.jsonl"), messages))
	assert.False(t, engine.t3AppendNeedsFullParse(t.Context(), parser.AgentCodex, "codex:bbbbbbbb-1111-4111-8111-bbbbbbbbbbbb", "", messages))
	assert.True(t, engine.t3AppendNeedsFullParse(t.Context(), parser.AgentCodex, "codex:aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa_22222222-2222-4222-8222-222222222222", "", messages))
}

func testT3HeaderlessDeliverySync(t *testing.T) {
	t.Helper()
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("T3CODE_HOME", filepath.Join(root, "custom-t3"))
			stateDir := filepath.Join(os.Getenv("T3CODE_HOME"), "userdata")
			state, statePath := newT3StateV2(t, stateDir)
			id := "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
			payload, err := json.Marshal(map[string]any{"nativeThreadRef": map[string]string{"nativeId": id}})
			require.NoError(t, err)
			driver := string(agent)
			if agent == parser.AgentClaude {
				driver = "claudeAgent"
			}
			instance := "custom-codex"
			if agent == parser.AgentClaude {
				instance = "claude-workspace"
			}
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('p', ?, ?, ?)`, driver, instance, string(payload))
			require.NoError(t, err)
			otherThread, err := json.Marshal(map[string]any{"nativeThreadRef": map[string]string{"nativeId": "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"}})
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('q', ?, ?, ?)`, driver, instance, string(otherThread))
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages VALUES ('other-human', 'other-human', 'user', '{"text":"/agent task","createdBy":"user"}')`)
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('other-human', 'q', '{"userMessageId":"other-human"}')`)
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
			var lines string
			if agent == parser.AgentCodex {
				lines = `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"` + id + `","cwd":"/workspace/example"}}` + "\n"
			}
			var lineBuilder strings.Builder
			texts := []string{"/agent task", "$daily task", "/typed task", "/same task"}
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
			assert.Equal(t, 2, sessions.Sessions[0].UserMessageCount)
			assert.Equal(t, 2, harnessMessages(t, archive, sessions.Sessions[0].ID))
			state, err = sql.Open("sqlite3", statePath)
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages (message_id, run_id, role, payload_json) VALUES ('next', 'next', 'user', '{"text":"/next task","createdBy":"agent"}')`)
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs (run_id, provider_thread_id, payload_json) VALUES ('next', 'p', '{"userMessageId":"next"}')`)
			require.NoError(t, err)
			require.NoError(t, state.Close())
			appendUser := func(text, uuid, parent string) {
				t.Helper()
				f, err := os.OpenFile(filepath.Join(sourceDir, filename), os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				if agent == parser.AgentCodex {
					_, err = f.WriteString(`{"timestamp":"2026-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n")
				} else {
					_, err = f.WriteString(`{"type":"user","timestamp":"2026-01-01T10:00:01Z","uuid":"` + uuid + `","parentUuid":"` + parent + `","sessionId":"` + id + `","message":{"role":"user","content":"` + text + `"}}` + "\n")
				}
				require.NoError(t, err)
				require.NoError(t, f.Close())
				require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			}
			appendUser("/next task", "u5", "u4")
			session, err := archive.GetSessionFull(t.Context(), sessions.Sessions[0].ID)
			require.NoError(t, err)
			assert.Equal(t, 2, session.UserMessageCount)
			assert.Equal(t, 3, harnessMessages(t, archive, session.ID))

			appendUser("/agent task", "u6", "u5")
			session, err = archive.GetSessionFull(t.Context(), sessions.Sessions[0].ID)
			require.NoError(t, err)
			assert.Equal(t, 4, session.UserMessageCount)
			assert.Equal(t, 2, harnessMessages(t, archive, session.ID))
		})
	}
}

func newT3StateV2(t *testing.T, stateDir string) (*sql.DB, string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(stateDir, 0o755))
	path := filepath.Join(stateDir, "statev2.sqlite")
	state, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	for _, q := range []string{
		`CREATE TABLE orchestration_v2_projection_messages (message_id TEXT PRIMARY KEY, run_id TEXT, role TEXT, payload_json TEXT)`,
		`CREATE TABLE orchestration_v2_projection_runs (run_id TEXT PRIMARY KEY, provider_thread_id TEXT, payload_json TEXT)`,
		`CREATE TABLE orchestration_v2_projection_provider_threads (provider_thread_id TEXT PRIMARY KEY, driver TEXT, provider_instance_id TEXT, payload_json TEXT)`,
		`CREATE TABLE orchestration_v2_projection_provider_turns (provider_thread_id TEXT, node_id TEXT, payload_json TEXT)`,
	} {
		_, err := state.ExecContext(t.Context(), q)
		require.NoError(t, err)
	}
	return state, path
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
