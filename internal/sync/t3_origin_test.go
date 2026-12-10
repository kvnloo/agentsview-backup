package sync

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestT3LateAttributionReparsesUnchangedTranscript(t *testing.T) {
	const codexThread = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	const codexRollout = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"
	for _, tc := range []struct {
		name, sessionID, nativeID, filename, transcript, driver, instance string
		agent                                                             parser.AgentType
		stagedBatched                                                     bool
	}{
		{
			name:      "Claude",
			sessionID: "late-claude", nativeID: "late-claude", filename: "late-claude.jsonl",
			transcript: `{"type":"user","timestamp":"2026-01-01T10:00:00Z","uuid":"u1","sessionId":"late-claude","message":{"role":"user","content":"/agent task"}}` + "\n",
			driver:     "claudeAgent", instance: "claude-workspace", agent: parser.AgentClaude,
		},
		{
			name:      "Codex staged batched write",
			sessionID: "codex:" + codexThread + "_" + codexRollout,
			nativeID:  codexThread, agent: parser.AgentCodex,
			filename: "rollout-2026-01-01T10-00-00-" + codexThread + "_" + codexRollout + ".jsonl",
			transcript: `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"` + codexThread + `_` + codexRollout + `","cwd":"/workspace/example","history_mode":"paginated"}}` + "\n" +
				`{"timestamp":"2026-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/agent task"}]}}` + "\n",
			driver: "codex", instance: "custom-codex", stagedBatched: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
			stateDir := filepath.Join(os.Getenv("T3CODE_HOME"), "userdata")
			state, statePath := newT3StateV2(t, stateDir)
			require.NoError(t, state.Close())

			sourceDir := filepath.Join(root, "source", "project")
			if tc.agent == parser.AgentCodex {
				sourceDir = filepath.Join(root, "source", "2026", "01", "01")
			}
			require.NoError(t, os.MkdirAll(sourceDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(sourceDir, tc.filename), []byte(tc.transcript), 0o600))

			archive := openTestDB(t)
			config := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{tc.agent: {filepath.Join(root, "source")}},
				Machine:   "local",
			}
			if tc.stagedBatched {
				config.StagedCodexParseMinBytes = 1
				config.CodexStagingDir = filepath.Join(root, "staging")
			}
			engine := NewEngine(t.Context(), archive, config)
			engine.homeDir = root
			// A sole-writer startup pass uses batched writes.
			engine.soleArchiveWriter.Store(tc.stagedBatched)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := archive.GetSessionFull(t.Context(), tc.sessionID)
			require.NoError(t, err)
			require.Equal(t, 1, before.UserMessageCount)
			require.Zero(t, harnessMessages(t, archive, tc.sessionID))

			state, err = sql.Open("sqlite3", statePath)
			require.NoError(t, err)
			threadPayload, err := json.Marshal(map[string]any{
				"nativeThreadRef": map[string]string{"nativeId": tc.nativeID},
			})
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads
				(provider_thread_id, driver, provider_instance_id, payload_json)
				VALUES ('p', ?, ?, ?)`, tc.driver, tc.instance, string(threadPayload))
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
			after, err := archive.GetSessionFull(t.Context(), tc.sessionID)
			require.NoError(t, err)
			assert.Zero(t, after.UserMessageCount)
			assert.Equal(t, 1, harnessMessages(t, archive, tc.sessionID))
			assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced,
				"unchanged T3 origin state should skip after it is recorded")

			if tc.agent != parser.AgentCodex {
				return // Only Codex full parses overwrite stored marks.
			}

			// A reparse during a T3 outage counts the command as typed. The
			// next sync after T3 returns must classify it again.
			// Close the cached reader so Windows can rename the state database.
			engine.t3Origins.close()
			require.NoError(t, os.Rename(statePath, statePath+".away"))
			require.NoError(t, engine.SyncSingleSessionContext(t.Context(), tc.sessionID))
			during, err := archive.GetSessionFull(t.Context(), tc.sessionID)
			require.NoError(t, err)
			require.Equal(t, 1, during.UserMessageCount)
			require.NoError(t, os.Rename(statePath+".away", statePath))
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			recovered, err := archive.GetSessionFull(t.Context(), tc.sessionID)
			require.NoError(t, err)
			assert.Zero(t, recovered.UserMessageCount)
			assert.Equal(t, 1, harnessMessages(t, archive, tc.sessionID))
		})
	}
}

func TestT3CodexMixedOriginsByTurn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	stateDir := filepath.Join(root, "t3", "userdata")
	state, _ := newT3StateV2(t, stateDir)
	var err error
	for _, q := range []string{
		`INSERT INTO orchestration_v2_projection_provider_threads (provider_thread_id, driver, provider_instance_id, payload_json) VALUES ('p', 'codex', 'custom-codex', '{"nativeThreadRef":{"nativeId":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"}}')`,
		`INSERT INTO orchestration_v2_projection_messages (message_id, role, payload_json) VALUES ('agent', 'user', '{"text":"/same", "createdBy":"agent"}'), ('human', 'user', '{"text":"/same", "createdBy":"user"}'), ('duplicate', 'user', '{"text":"/duplicate", "createdBy":"agent"}'), ('no-turn', 'user', '{"text":"/no-turn", "createdBy":"agent"}')`,
		`INSERT INTO orchestration_v2_projection_runs (provider_thread_id, payload_json) VALUES ('p', '{"userMessageId":"agent", "rootNodeId":"node-agent"}'), ('p', '{"userMessageId":"human", "rootNodeId":"node-human"}'), ('p', '{"userMessageId":"duplicate", "rootNodeId":"node-duplicate"}'), ('p', '{"userMessageId":"no-turn", "rootNodeId":"node-no-turn"}')`,
		`INSERT INTO orchestration_v2_projection_provider_turns (provider_thread_id, node_id, payload_json) VALUES ('p', 'node-agent', '{"nativeTurnRef":{"nativeId":"turn-agent"}}'), ('p', 'node-human', '{"nativeTurnRef":{"nativeId":"turn-human"}}'), ('p', 'node-duplicate', '{"nativeTurnRef":{"nativeId":"turn-duplicate"}}'), ('p', 'node-no-turn', '{"nativeTurnRef":{"nativeId":"turn-no-turn"}}')`,
	} {
		_, err := state.ExecContext(t.Context(), q)
		require.NoError(t, err)
	}
	require.NoError(t, state.Close())
	sourceDir := filepath.Join(root, "source", "2026", "01", "01")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	lines := `{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa","cwd":"/workspace/example","history_mode":"paginated"}}` + "\n" +
		`{"timestamp":"2026-01-01T10:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/no-turn"}]}}` + "\n" +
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
	require.Len(t, messages, 6)
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, messages[0].SourceSubtype, "no turn ID in transcript")
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, messages[1].SourceSubtype, "matching turn ID")
	for _, message := range messages[2:] {
		assert.Empty(t, message.SourceSubtype)
	}
}

func TestT3AppendNeedsFullParseOnlyForManagedSessions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	state, _ := newT3StateV2(t, filepath.Join(root, "t3", "userdata"))
	_, err := state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_provider_threads (provider_thread_id, driver, provider_instance_id, payload_json) VALUES ('claude', 'claudeAgent', 'claude-workspace', '{"nativeThreadRef":{"nativeId":"managed-claude"}}'), ('codex', 'codex', 'custom-codex', '{"nativeThreadRef":{"nativeId":"aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"}}')`)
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

func TestT3DeliverySync(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("T3CODE_HOME", filepath.Join(root, "custom-t3"))
			stateDir := filepath.Join(os.Getenv("T3CODE_HOME"), "userdata")
			state, _ := newT3StateV2(t, stateDir)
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
			f, err := os.OpenFile(filepath.Join(sourceDir, filename), os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			if agent == parser.AgentCodex {
				_, err = f.WriteString(`{"timestamp":"2026-01-01T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"/agent task"}]}}` + "\n")
			} else {
				_, err = f.WriteString(`{"type":"user","timestamp":"2026-01-01T10:00:01Z","uuid":"u4","parentUuid":"u3","sessionId":"` + id + `","message":{"role":"user","content":"/agent task"}}` + "\n")
			}
			require.NoError(t, err)
			require.NoError(t, f.Close())
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			session, err := archive.GetSessionFull(t.Context(), sessions.Sessions[0].ID)
			require.NoError(t, err)
			assert.Equal(t, 4, session.UserMessageCount)
			assert.Equal(t, 1, harnessMessages(t, archive, session.ID))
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
		`CREATE TABLE effect_sql_migrations (migration_id INTEGER PRIMARY KEY, created_at TEXT, name TEXT)`,
		`INSERT INTO effect_sql_migrations VALUES (` + strconv.Itoa(t3LatestMigrationID) + `, '', 'Latest')`,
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

const t3HeaderPrompt = `[T3 Code: the agent in T3 thread "Planner" sent this message, not the user.]` + "\n" + `quoted by a person`

// syncT3HeaderSession syncs one Claude session whose only message opens with a
// T3 sender header, against a T3 database holding that text from sender, and
// reports whether the message was kept as a typed prompt.
func syncT3HeaderSession(t *testing.T, sender string, mutate func(state *sql.DB)) (typed, delivered int) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	state, _ := newT3StateV2(t, filepath.Join(os.Getenv("T3CODE_HOME"), "userdata"))
	const id = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	exec := func(query string, args ...any) {
		_, err := state.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO orchestration_v2_projection_provider_threads VALUES ('p', 'claudeAgent', 'claude-workspace', ?)`, `{"nativeThreadRef":{"nativeId":"`+id+`"}}`)
	message, err := json.Marshal(map[string]string{"text": t3HeaderPrompt, "createdBy": sender})
	require.NoError(t, err)
	exec(`INSERT INTO orchestration_v2_projection_messages VALUES ('m', 'm', 'user', ?)`, string(message))
	exec(`INSERT INTO orchestration_v2_projection_runs VALUES ('r', 'p', '{"userMessageId":"m"}')`)
	if mutate != nil {
		mutate(state)
	}
	require.NoError(t, state.Close())

	sourceDir := filepath.Join(root, "source", "project")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	line, err := json.Marshal(map[string]any{
		"type": "user", "timestamp": "2026-01-01T10:00:00Z", "uuid": "u1", "sessionId": id,
		"message": map[string]string{"role": "user", "content": t3HeaderPrompt},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, id+".jsonl"), append(line, '\n'), 0o600))
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "source")}}, Machine: "local"})
	engine.homeDir = root
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	session, err := archive.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	return session.UserMessageCount, harnessMessages(t, archive, id)
}

func TestT3HeaderLeadingMessageCountsOnlyWithHumanOrigin(t *testing.T) {
	t.Run("human origin counts once", func(t *testing.T) {
		typed, delivered := syncT3HeaderSession(t, "user", nil)
		assert.Equal(t, 1, typed)
		assert.Zero(t, delivered)
	})
	t.Run("agent origin stays a delivery", func(t *testing.T) {
		typed, delivered := syncT3HeaderSession(t, "agent", nil)
		assert.Zero(t, typed)
		assert.Equal(t, 1, delivered)
	})
	t.Run("mixed origins stay a delivery", func(t *testing.T) {
		typed, delivered := syncT3HeaderSession(t, "user", func(state *sql.DB) {
			message, err := json.Marshal(map[string]string{"text": t3HeaderPrompt, "createdBy": "agent"})
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_messages VALUES ('m2', 'm2', 'user', ?)`, string(message))
			require.NoError(t, err)
			_, err = state.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('r2', 'p', '{"userMessageId":"m2"}')`)
			require.NoError(t, err)
		})
		assert.Zero(t, typed)
		assert.Equal(t, 1, delivered)
	})
}

func TestT3RejectsUnsupportedProducerFormat(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(state *sql.DB)
		typed  int
	}{
		{"current", nil, 1},
		{"newer", func(state *sql.DB) {
			_, err := state.ExecContext(t.Context(), `INSERT INTO effect_sql_migrations VALUES (?, '', 'Newer')`, t3LatestMigrationID+1)
			require.NoError(t, err)
		}, 0},
		{"unreadable", func(state *sql.DB) {
			_, err := state.ExecContext(t.Context(), `DROP TABLE effect_sql_migrations`)
			require.NoError(t, err)
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typed, delivered := syncT3HeaderSession(t, "user", tc.mutate)
			assert.Equal(t, tc.typed, typed)
			assert.Equal(t, 1-tc.typed, delivered)
		})
	}
}
