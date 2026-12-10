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
			// next sync after T3 returns must classify it again. Point T3 at a
			// missing home instead of renaming the open database file, which
			// Windows refuses.
			t.Setenv("T3CODE_HOME", filepath.Join(root, "t3-away"))
			require.NoError(t, engine.SyncSingleSessionContext(t.Context(), tc.sessionID))
			during, err := archive.GetSessionFull(t.Context(), tc.sessionID)
			require.NoError(t, err)
			require.Equal(t, 1, during.UserMessageCount)
			t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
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
		`INSERT INTO effect_sql_migrations VALUES (127, '', 'Baseline')`,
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

const t3HeaderNote = `[T3 Code: the agent in T3 thread "Planner" sent this message, not the user.]`
const t3HeaderBody = `quoted by a person`

// t3HeaderPrompt is the transcript text T3 emits for an agent-sent body.
const t3HeaderPrompt = t3HeaderNote + "\n\n" + t3HeaderBody

// t3Row is one T3 message and the run that delivered it.
type t3Row struct {
	text, createdBy, creationSource, senderThreadID, scheduledTaskID string
	linkedSender                                                     bool
}

func (r t3Row) payload(t *testing.T) string {
	t.Helper()
	m := map[string]any{"text": r.text, "createdBy": r.createdBy}
	if r.linkedSender {
		m["linkedSender"] = map[string]string{"threadId": "r", "environmentId": "e", "title": "x"}
	}
	if r.creationSource != "" {
		m["creationSource"] = r.creationSource
	}
	if r.senderThreadID != "" {
		m["senderThreadId"] = r.senderThreadID
	}
	if r.scheduledTaskID != "" {
		m["scheduledTaskId"] = r.scheduledTaskID
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)
	return string(b)
}

// t3AgentHeaderRow is how T3 stores the message behind t3HeaderPrompt.
func t3AgentHeaderRow() t3Row {
	return t3Row{text: t3HeaderBody, createdBy: "agent", creationSource: "mcp", senderThreadID: "Planner"}
}

// newT3Archive syncs a new Claude session built from transcript texts against
// a T3 database holding rows, and returns the archive and engine.
func newT3Archive(t *testing.T, migration int, rows []t3Row, texts []string, cfg func(*EngineConfig), mutateState ...func(*sql.DB)) (*db.DB, *Engine, string, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	state, _ := newT3StateV2(t, filepath.Join(os.Getenv("T3CODE_HOME"), "userdata"))
	exec := func(query string, args ...any) {
		_, err := state.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	if migration != 0 {
		exec(`INSERT INTO effect_sql_migrations VALUES (?, '', 'Test')`, migration)
	}
	const id = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	if rows != nil { // no rows leaves the session unmanaged by T3
		exec(`INSERT INTO orchestration_v2_projection_provider_threads VALUES ('p', 'claudeAgent', 'claude-workspace', ?)`, `{"nativeThreadRef":{"nativeId":"`+id+`"}}`)
	}
	for i, row := range rows {
		mid := "m" + strconv.Itoa(i)
		exec(`INSERT INTO orchestration_v2_projection_messages VALUES (?, ?, 'user', ?)`, mid, mid, row.payload(t))
		exec(`INSERT INTO orchestration_v2_projection_runs VALUES (?, 'p', ?)`, "r"+mid, `{"userMessageId":"`+mid+`"}`)
	}
	for _, mutate := range mutateState {
		mutate(state)
	}
	require.NoError(t, state.Close())
	sourceDir := filepath.Join(root, "source", "project")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	var lines []byte
	for i, text := range texts {
		line, err := json.Marshal(map[string]any{
			"type": "user", "timestamp": "2026-01-01T10:00:00Z", "uuid": "u" + strconv.Itoa(i), "sessionId": id,
			"message": map[string]string{"role": "user", "content": text},
		})
		require.NoError(t, err)
		lines = append(lines, append(line, '\n')...)
	}
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, id+".jsonl"), lines, 0o600))
	archive := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "source")}}, Machine: "local"}
	if cfg != nil {
		cfg(&config)
	}
	engine := NewEngine(t.Context(), archive, config)
	engine.homeDir = root
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	return archive, engine, id, filepath.Join(sourceDir, id+".jsonl")
}

func t3Counts(t *testing.T, archive *db.DB, id string) (typed, delivered int) {
	t.Helper()
	sessions, err := archive.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, sessions.Sessions, 1)
	session, err := archive.GetSessionFull(t.Context(), sessions.Sessions[0].ID)
	require.NoError(t, err)
	return session.UserMessageCount, harnessMessages(t, archive, sessions.Sessions[0].ID)
}

func TestT3DuplicateAgentDeliveriesStayDeliveries(t *testing.T) {
	rows := []t3Row{t3AgentHeaderRow(), t3AgentHeaderRow()}
	archive, _, id, _ := newT3Archive(t, 0, rows, []string{t3HeaderPrompt, t3HeaderPrompt}, nil)
	typed, delivered := t3Counts(t, archive, id)
	assert.Zero(t, typed)
	assert.Equal(t, 2, delivered)

	// A transcript copy T3 did not send leaves authorship unclear.
	archive, _, id, _ = newT3Archive(t, 0, rows[:1], []string{t3HeaderPrompt, t3HeaderPrompt}, nil)
	typed, delivered = t3Counts(t, archive, id)
	assert.Equal(t, 2, typed)
	assert.Zero(t, delivered)
}

// The same transcript must count the same whether it was synced locally
// without T3 state, imported from another machine, or appended incrementally.
func TestT3HeaderWithoutOriginEvidenceStaysTypedOnEveryPath(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []t3Row
		cfg  func(*EngineConfig)
	}{
		{"local without T3 state", nil, nil},
		// T3 holds an agent row for the text, but a remote or rewritten
		// archive must not read this machine's T3 database.
		{"remote import", []t3Row{t3AgentHeaderRow()}, func(c *EngineConfig) { c.IDPrefix = "host~" }},
		{"path rewritten", []t3Row{t3AgentHeaderRow()}, func(c *EngineConfig) { c.PathRewriter = func(p string) string { return p } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive, _, id, _ := newT3Archive(t, 0, tc.rows, []string{t3HeaderPrompt}, tc.cfg)
			typed, delivered := t3Counts(t, archive, id)
			assert.Equal(t, 1, typed)
			assert.Zero(t, delivered)
		})
	}
}

func TestT3IncrementalHeaderWithoutOriginKeepsTypedPrompt(t *testing.T) {
	archive, engine, id, path := newT3Archive(t, 0, nil, []string{"first typed prompt"}, nil)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	line, err := json.Marshal(map[string]any{
		"type": "user", "timestamp": "2026-01-01T10:00:01Z", "uuid": "u1", "parentUuid": "u0", "sessionId": id,
		"message": map[string]string{"role": "user", "content": t3HeaderPrompt},
	})
	require.NoError(t, err)
	_, err = f.Write(append(line, '\n'))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	typed, delivered := t3Counts(t, archive, id)
	assert.Equal(t, 2, typed)
	assert.Zero(t, delivered)
}

// Vectors from T3 Code's withMessageSenderNote contract test
// (packages/contracts/src/orchestrationV2.test.ts), which also pins its
// LEADING_COMMAND rule. A drift in either breaks these.
func TestT3ProducerContractVectors(t *testing.T) {
	linkedNote := `[T3 Code: the agent in T3 thread "r" on linked environment "e" sent this message, not the user.]`
	for _, tc := range []struct {
		name      string
		row       t3Row
		emitted   string
		delivered bool
	}{
		{"sender thread", t3Row{text: "Hi", createdBy: "agent", creationSource: "mcp", senderThreadID: "t"}, `[T3 Code: the agent in T3 thread "t" sent this message, not the user.]` + "\n\nHi", true},
		{"leading slash command", t3Row{text: " /git/review staged", createdBy: "agent", creationSource: "mcp", senderThreadID: "t"}, " /git/review staged", true},
		{"leading skill", t3Row{text: "$deploy ship it", createdBy: "agent", creationSource: "mcp", senderThreadID: "t"}, "$deploy ship it", true},
		{"linked sender", t3Row{text: "Hi", createdBy: "agent", creationSource: "mcp", linkedSender: true}, linkedNote + "\n\nHi", true},
		{"scheduled", t3Row{text: "Hi", createdBy: "user", creationSource: "web", scheduledTaskID: "s"}, `[T3 Code: scheduled task "s" sent this prompt, not the user typing in this chat.]` + "\n\nHi", true},
		{"tools", t3Row{text: "Hi", createdBy: "agent", creationSource: "mcp"}, "[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]\n\nHi", true},
		{"typed", t3Row{text: "Hi", createdBy: "user", creationSource: "web"}, "Hi", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive, _, id, _ := newT3Archive(t, 0, []t3Row{tc.row}, []string{tc.emitted}, nil)
			typed, delivered := t3Counts(t, archive, id)
			if tc.delivered {
				assert.Zero(t, typed)
				assert.Equal(t, 1, delivered)
			} else {
				assert.Equal(t, 1, typed)
				assert.Zero(t, delivered)
			}
		})
	}
}

func TestT3HeaderLeadingMessageCountsOnlyWithHumanOrigin(t *testing.T) {
	human := t3Row{text: t3HeaderPrompt, createdBy: "user"}
	t.Run("human origin counts once", func(t *testing.T) {
		archive, _, id, _ := newT3Archive(t, 0, []t3Row{human}, []string{t3HeaderPrompt}, nil)
		typed, delivered := t3Counts(t, archive, id)
		assert.Equal(t, 1, typed)
		assert.Zero(t, delivered)
	})
	t.Run("mixed origins stay typed", func(t *testing.T) {
		archive, _, id, _ := newT3Archive(t, 0, []t3Row{human, t3AgentHeaderRow()}, []string{t3HeaderPrompt}, nil)
		typed, delivered := t3Counts(t, archive, id)
		assert.Equal(t, 1, typed)
		assert.Zero(t, delivered)
	})
}

// A producer schema newer than t3LatestMigrationID, or one whose migration
// table cannot be read, is not trusted: the agent row is ignored and the
// message stays a typed prompt. Supported schemas keep the delivery.
func TestT3ProducerMigrationGate(t *testing.T) {
	dropMigrations := func(state *sql.DB) {
		_, err := state.ExecContext(t.Context(), `DROP TABLE effect_sql_migrations`)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		name      string
		migration int
		mutate    func(state *sql.DB)
		typed     int
	}{
		{"128", 128, nil, 0},
		{"latest", t3LatestMigrationID, nil, 0},
		{"newer", t3LatestMigrationID + 1, nil, 1},
		{"unreadable", 0, dropMigrations, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(*sql.DB)
			if tc.mutate != nil {
				mutate = append(mutate, tc.mutate)
			}
			archive, _, id, _ := newT3Archive(t, tc.migration, []t3Row{t3AgentHeaderRow()}, []string{t3HeaderPrompt}, nil, mutate...)
			typed, delivered := t3Counts(t, archive, id)
			assert.Equal(t, tc.typed, typed)
			assert.Equal(t, 1-tc.typed, delivered)
		})
	}
}

func t3ReportTexts() map[string]string {
	return map[string]string{
		"delegated task":  "Delegated task node:delegated-task:abc in child thread xyz [completed]: done",
		"delegated tasks": "Delegated tasks node:delegated-task:abc need input",
		"pull request":    "Update on pull request #1 (https://example.com/pull/1), which T3 Code is watching for you:\nupdated",
	}
}

// A person can type a delegated-task report or pull-request notice, so it is a
// delivery only when T3 proves an agent sent it.
func TestT3ReportPrefixesCountAsDeliveriesOnlyWithAgentOrigin(t *testing.T) {
	for name, text := range t3ReportTexts() {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name           string
				rows           []t3Row
				typed, deliver int
			}{
				{"no T3 state", nil, 1, 0},
				{"human origin", []t3Row{{text: text, createdBy: "user"}}, 1, 0},
				{"agent origin", []t3Row{{text: text, createdBy: "agent"}}, 0, 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					archive, _, id, _ := newT3Archive(t, 0, tc.rows, []string{text}, nil)
					typed, delivered := t3Counts(t, archive, id)
					assert.Equal(t, tc.typed, typed)
					assert.Equal(t, tc.deliver, delivered)
				})
			}
		})
	}
}

// A stop-hook reply, every T3 delivery class (relayed agent message, delegated
// task report, pull-request watch update), and a typed prompt that quotes a
// header mid-text, all in one Claude session with T3 agent rows for the
// deliveries. Only the quoted prompt is typed.
func TestT3DeliveryTypesAndQuotedHeaderCounts(t *testing.T) {
	const linked = `[T3 Code: the agent in T3 thread "r" on linked environment "e" sent this message, not the user.]`
	const scheduled = `[T3 Code: scheduled task "s" sent this prompt, not the user typing in this chat.]`
	const tools = "[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]"
	reports := t3ReportTexts()
	rows := []t3Row{
		t3AgentHeaderRow(),
		{text: "linked", createdBy: "agent", creationSource: "mcp", linkedSender: true},
		{text: "sched", createdBy: "user", creationSource: "web", scheduledTaskID: "s"},
		{text: "tooled", createdBy: "agent", creationSource: "mcp"},
		{text: reports["delegated task"], createdBy: "agent"},
		{text: reports["pull request"], createdBy: "agent"},
	}
	texts := []string{
		t3HeaderPrompt,
		linked + "\n\nlinked",
		scheduled + "\n\nsched",
		tools + "\n\ntooled",
		reports["delegated task"],
		reports["pull request"],
		`<hook_prompt hook_run_id="stop:abc">continue</hook_prompt>`,
		"please explain why this says " + t3HeaderNote + " in the log",
	}
	archive, _, id, _ := newT3Archive(t, 0, rows, texts, nil)
	typed, delivered := t3Counts(t, archive, id)
	assert.Equal(t, 1, typed)
	assert.Equal(t, 7, delivered)
}

// The Codex counterpart: T3 ties each agent-sent turn to its transcript turn
// ID, while the stop-hook reply needs no T3 row and the quoted-header prompt
// has a person's turn. Only the quoted prompt is typed.
func TestT3CodexDeliveryTypesAndQuotedHeaderCounts(t *testing.T) {
	const threadID = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	reports := t3ReportTexts()
	relayed := t3AgentHeaderRow()
	quoted := "please explain why this says " + t3HeaderNote + " in the log"
	turns := []struct {
		id, text string
		row      *t3Row
	}{
		{"turn-relayed", t3HeaderPrompt, &relayed},
		{"turn-delegated", reports["delegated task"], &t3Row{text: reports["delegated task"], createdBy: "agent"}},
		{"turn-pr", reports["pull request"], &t3Row{text: reports["pull request"], createdBy: "agent"}},
		{"turn-stop", `<hook_prompt hook_run_id="stop:abc">continue</hook_prompt>`, nil},
		{"turn-quoted", quoted, &t3Row{text: quoted, createdBy: "user"}},
	}
	root := t.TempDir()
	t.Setenv("T3CODE_HOME", filepath.Join(root, "t3"))
	state, _ := newT3StateV2(t, filepath.Join(root, "t3", "userdata"))
	exec := func(query string, args ...any) {
		_, err := state.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO orchestration_v2_projection_provider_threads VALUES ('p', 'codex', 'custom-codex', ?)`, `{"nativeThreadRef":{"nativeId":"`+threadID+`"}}`)
	var lines strings.Builder
	lines.WriteString(`{"timestamp":"2026-01-01T10:00:00Z","type":"session_meta","payload":{"id":"` + threadID + `","cwd":"/workspace/example","history_mode":"paginated"}}` + "\n")
	for _, turn := range turns {
		if turn.row != nil {
			exec(`INSERT INTO orchestration_v2_projection_messages VALUES (?, ?, 'user', ?)`, turn.id, turn.id, turn.row.payload(t))
			exec(`INSERT INTO orchestration_v2_projection_runs VALUES (?, 'p', ?)`, "r"+turn.id, `{"userMessageId":"`+turn.id+`","rootNodeId":"node-`+turn.id+`"}`)
			exec(`INSERT INTO orchestration_v2_projection_provider_turns VALUES ('p', ?, ?)`, "node-"+turn.id, `{"nativeTurnRef":{"nativeId":"`+turn.id+`"}}`)
		}
		context, err := json.Marshal(map[string]any{"timestamp": "2026-01-01T10:00:01Z", "type": "turn_context", "payload": map[string]string{"turn_id": turn.id}})
		require.NoError(t, err)
		message, err := json.Marshal(map[string]any{"timestamp": "2026-01-01T10:00:02Z", "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": turn.text}},
		}})
		require.NoError(t, err)
		lines.Write(context)
		lines.WriteString("\n")
		lines.Write(message)
		lines.WriteString("\n")
	}
	require.NoError(t, state.Close())
	sourceDir := filepath.Join(root, "source", "2026", "01", "01")
	require.NoError(t, os.MkdirAll(sourceDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "rollout-2026-01-01T10-00-00-"+threadID+"_bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb.jsonl"), []byte(lines.String()), 0o600))
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {filepath.Join(root, "source")}}, Machine: "local"})
	engine.homeDir = root
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	typed, delivered := t3Counts(t, archive, "")
	assert.Equal(t, 1, typed)
	assert.Equal(t, 4, delivered)
}

func removeT3Thread(t *testing.T) {
	t.Helper()
	state, err := sql.Open("sqlite3", filepath.Join(os.Getenv("T3CODE_HOME"), "userdata", "statev2.sqlite"))
	require.NoError(t, err)
	_, err = state.ExecContext(t.Context(), `DELETE FROM orchestration_v2_projection_provider_threads`)
	require.NoError(t, err)
	require.NoError(t, state.Close())
}

// When T3 stops listing a thread after its messages were classified, the next
// sync compares the stored signature with the empty origin set and restores
// the typed count, with or without an appended line.
func TestT3DisappearedThreadRestoresTypedCount(t *testing.T) {
	for _, appended := range []bool{false, true} {
		name := "unchanged transcript"
		if appended {
			name = "appended transcript"
		}
		t.Run(name, func(t *testing.T) {
			archive, engine, id, path := newT3Archive(t, 0, []t3Row{t3AgentHeaderRow()}, []string{t3HeaderPrompt}, nil)
			typed, delivered := t3Counts(t, archive, id)
			require.Zero(t, typed)
			require.Equal(t, 1, delivered)

			removeT3Thread(t)
			want := 1
			if appended {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				line, err := json.Marshal(map[string]any{
					"type": "user", "timestamp": "2026-01-01T10:00:01Z", "uuid": "u1", "parentUuid": "u0", "sessionId": id,
					"message": map[string]string{"role": "user", "content": "/next task"},
				})
				require.NoError(t, err)
				_, err = f.Write(append(line, '\n'))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				want = 2
			}
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			typed, delivered = t3Counts(t, archive, id)
			assert.Equal(t, want, typed)
			assert.Zero(t, delivered)
		})
	}
}
