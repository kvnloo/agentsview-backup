package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

func TestCopilotSubagentUpgradePreservesArchive(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "subagents.jsonl")
	content, err := os.ReadFile("../parser/testdata/data-version-corpus/copilot/session-state/subagents.jsonl")
	require.NoError(t, err)
	dbtest.WriteTestFile(t, path, content)
	provider, ok := parser.NewProvider(parser.AgentCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	archive := dbtest.OpenTestDB(t)
	const parentID = "copilot:subagents"
	const previous = 211
	// The previous parser stored child messages in the parent, with this
	// same source fingerprint. No source edit should be needed to split it.
	require.NoError(t, archive.UpsertSessionWithMessages(t.Context(), db.Session{
		ID: parentID, Agent: "copilot", Project: "unknown", Machine: "local",
		FilePath: &path, FileHash: &fingerprint.Hash, FileSize: &fingerprint.Size, FileMtime: &fingerprint.MTimeNS,
		MessageCount: 2, UserMessageCount: 1,
	}, []db.Message{
		{SessionID: parentID, Ordinal: 0, Role: "user", Content: "Review the example module."},
		{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "The module exports one function."},
	}))
	missingPath := filepath.Join(root, "session-state", "missing.jsonl")
	for _, session := range []db.Session{
		{ID: "copilot:missing", Agent: "copilot", Project: "unknown", Machine: "local", FilePath: &missingPath},
		{ID: "unaffected", Agent: "claude", Project: "unknown", Machine: "local"},
	} {
		require.NoError(t, archive.UpsertSessionWithMessages(t.Context(), session, []db.Message{
			{SessionID: session.ID, Ordinal: 0, Role: "user", Content: "Retain this archived conversation."},
		}))
		require.NoError(t, archive.SetSessionDataVersion(t.Context(), session.ID, previous))
	}
	name := "Saved review"
	require.NoError(t, archive.RenameSession(t.Context(), parentID, &name))
	_, err = archive.StarSession(t.Context(), parentID)
	require.NoError(t, err)
	require.NoError(t, archive.SetSessionDataVersion(t.Context(), parentID, previous))
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", previous))
		return err
	}))
	dbPath := archive.Path()
	require.NoError(t, archive.Close())
	archive, err = db.OpenIsolated(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	assert.False(t, archive.NeedsResync(), "this upgrade must not rebuild the archive")
	assert.Equal(t, previous, archive.GetSessionDataVersion(t.Context(), parentID))
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), "unaffected"))
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	parent, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, &path, parent.FilePath)
	assert.Equal(t, &name, parent.DisplayName)
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), parentID))
	children, err := archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	assert.Equal(t, []string{"copilot:subagents:agent:child-a", "copilot:subagents:agent:child-b"}, []string{children[0].ID, children[1].ID})
	for id, want := range map[string]int{parentID: 10, children[0].ID: 7, children[1].ID: 3} {
		usage, err := archive.GetSessionUsage(t.Context(), id, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, want, usage.TotalOutputTokens)
	}
	messages, err := archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "The review is complete.", messages[2].Content)
	assert.Equal(t, children[0].ID, messages[1].ToolCalls[0].SubagentSessionID)
	retained, err := archive.GetAllMessages(t.Context(), "copilot:missing")
	require.NoError(t, err)
	require.Len(t, retained, 1)
	assert.Equal(t, "Retain this archived conversation.", retained[0].Content)
	assert.Equal(t, previous, archive.GetSessionDataVersion(t.Context(), "copilot:missing"))
	starred, err := archive.ListSessions(t.Context(), db.SessionFilter{Starred: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, starred.Sessions, 1)
	assert.Equal(t, parentID, starred.Sessions[0].ID)
	assert.Zero(t, engine.SyncAll(t.Context(), nil).Synced, "unchanged multi-session sources stay fresh")
}

func TestCopilotSubagentStoreRefresh(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
model TEXT,input_tokens INTEGER,output_tokens INTEGER,cache_read_tokens INTEGER,
cache_write_tokens INTEGER,reasoning_tokens INTEGER,created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id,id);
INSERT INTO sessions VALUES('one'),('two');
INSERT INTO assistant_usage_events VALUES
(1,'one',NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:02Z'),
(2,'one','child','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z'),
(3,'two','child','gpt-5.4',100,4,0,0,0,'2026-11-01T10:00:03Z');`)
	require.NoError(t, err)
	for _, id := range []string{"one", "two"} {
		dbtest.WriteTestFile(t, filepath.Join(root, "session-state", id, "events.jsonl"), fmt.Appendf(nil,
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":%q}}
{"type":"user.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Review module"}}
{"type":"subagent.started","agentId":"child","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore"}}
`, id))
	}
	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	beforeBytes := parser.CopilotTranscriptBytesRead()
	_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events VALUES
(4,'one','child','gpt-5.4',100,5,0,0,0,'2026-11-01T10:00:04Z');`)
	require.NoError(t, err)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{storePath + "-wal"}))
	assert.Equal(t, beforeBytes, parser.CopilotTranscriptBytesRead(), "store-only updates reuse unchanged transcript fingerprints")
	for id, want := range map[string]int{"copilot:one": 2, "copilot:one:agent:child": 8, "copilot:two:agent:child": 4} {
		usage, err := archive.GetSessionUsage(t.Context(), id, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		assert.Equal(t, want, usage.TotalOutputTokens)
	}
	for _, id := range []string{"copilot:one", "copilot:two"} {
		children, err := archive.GetChildSessions(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, children, 1)
		assert.Equal(t, id+":agent:child", children[0].ID, "agent IDs are scoped to their source session")
	}
}

func TestCopilotSubagentInterruptedImportRecoversUnchangedSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		syncSingle bool
	}{
		{name: "batch sync"},
		{name: "single session sync", syncSingle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "session-state", "subagents.jsonl")
			content, err := os.ReadFile("../parser/testdata/data-version-corpus/copilot/session-state/subagents.jsonl")
			require.NoError(t, err)
			dbtest.WriteTestFile(t, path, content)

			archive := dbtest.OpenTestDB(t)
			raw, err := sql.Open("sqlite3", archive.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })

			const (
				parentID = "copilot:subagents"
				childAID = "copilot:subagents:agent:child-a"
				childBID = "copilot:subagents:agent:child-b"
			)
			_, err = raw.ExecContext(t.Context(), `
				CREATE TRIGGER fail_copilot_child_b
				BEFORE INSERT ON sessions
				WHEN NEW.id = 'copilot:subagents:agent:child-b'
				BEGIN
					SELECT RAISE(FAIL, 'injected Copilot child write failure');
				END;
			`)
			require.NoError(t, err)

			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			if tc.syncSingle {
				err := engine.SyncSingleSession(parentID)
				require.Error(t, err)
			} else {
				stats := engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 2, stats.Synced, "parent and child-a commit before child-b fails")
				assert.Equal(t, 1, stats.Failed)
			}

			parent, err := archive.GetSession(t.Context(), parentID)
			require.NoError(t, err)
			require.NotNil(t, parent)
			assert.Less(t, parent.DataVersion, db.CurrentDataVersion(),
				"parent must stay retryable until every child commits")

			childA, err := archive.GetSession(t.Context(), childAID)
			require.NoError(t, err)
			require.NotNil(t, childA)
			assert.Less(t, childA.DataVersion, db.CurrentDataVersion(),
				"committed child must stay retryable until every sibling commits")

			childB, err := archive.GetSession(t.Context(), childBID)
			require.NoError(t, err)
			assert.Nil(t, childB)

			_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_copilot_child_b`)
			require.NoError(t, err)

			// A restarted engine seeing the unchanged source must recover
			// the missing child and promote all members together.
			restarted := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
				Machine:   "local",
			})
			t.Cleanup(restarted.Close)

			if tc.syncSingle {
				require.NoError(t, restarted.SyncSingleSession(parentID))
			} else {
				retry := restarted.SyncAll(t.Context(), nil)
				assert.Equal(t, 3, retry.Synced)
				assert.Zero(t, retry.Failed)
			}

			for _, id := range []string{parentID, childAID, childBID} {
				assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), id),
					"session %s should reach current data version once complete", id)
			}
			children, err := archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 2)
			assert.Equal(t, []string{childAID, childBID}, []string{children[0].ID, children[1].ID})
			for id, want := range map[string]int{parentID: 10, childAID: 7, childBID: 3} {
				usage, err := archive.GetSessionUsage(t.Context(), id, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, want, usage.TotalOutputTokens)
			}

			assert.Zero(t, restarted.SyncAll(t.Context(), nil).Synced,
				"unchanged recovered source must stay fresh")
		})
	}
}

func TestCopilotSubagentInterruptedUpgradeRecoversUnchangedSource(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "subagents.jsonl")
	content, err := os.ReadFile("../parser/testdata/data-version-corpus/copilot/session-state/subagents.jsonl")
	require.NoError(t, err)
	dbtest.WriteTestFile(t, path, content)

	provider, ok := parser.NewProvider(parser.AgentCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)

	archive := dbtest.OpenTestDB(t)
	const (
		parentID = "copilot:subagents"
		childAID = "copilot:subagents:agent:child-a"
		childBID = "copilot:subagents:agent:child-b"
		previous = 211
	)
	require.NoError(t, archive.UpsertSessionWithMessages(t.Context(), db.Session{
		ID: parentID, Agent: "copilot", Project: "unknown", Machine: "local",
		FilePath: &path, FileHash: &fingerprint.Hash, FileSize: &fingerprint.Size, FileMtime: &fingerprint.MTimeNS,
		MessageCount: 2, UserMessageCount: 1,
	}, []db.Message{
		{SessionID: parentID, Ordinal: 0, Role: "user", Content: "Review the example module."},
		{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "The module exports one function."},
	}))
	name := "Saved review"
	require.NoError(t, archive.RenameSession(t.Context(), parentID, &name))
	_, err = archive.StarSession(t.Context(), parentID)
	require.NoError(t, err)
	require.NoError(t, archive.SetSessionDataVersion(t.Context(), parentID, previous))
	require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", previous))
		return err
	}))
	dbPath := archive.Path()
	require.NoError(t, archive.Close())

	archive, err = db.OpenIsolated(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	require.Equal(t, previous, archive.GetSessionDataVersion(t.Context(), parentID))

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_copilot_upgrade_child_b
		BEFORE INSERT ON sessions
		WHEN NEW.id = 'copilot:subagents:agent:child-b'
		BEGIN
			SELECT RAISE(FAIL, 'injected upgrade interruption');
		END;
	`)
	require.NoError(t, err)

	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	failed := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, failed.Synced)
	assert.Equal(t, 1, failed.Failed)
	assert.Less(t, archive.GetSessionDataVersion(t.Context(), parentID), db.CurrentDataVersion(),
		"interrupted Copilot upgrade must leave parent below current data version")
	childB, err := archive.GetSession(t.Context(), childBID)
	require.NoError(t, err)
	assert.Nil(t, childB)

	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_copilot_upgrade_child_b`)
	require.NoError(t, err)

	restarted := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(restarted.Close)
	recovered := restarted.SyncAll(t.Context(), nil)
	assert.Equal(t, 3, recovered.Synced)
	assert.Zero(t, recovered.Failed)

	parent, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Equal(t, &name, parent.DisplayName)
	assert.Equal(t, db.CurrentDataVersion(), archive.GetSessionDataVersion(t.Context(), parentID))
	children, err := archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	assert.Equal(t, []string{childAID, childBID}, []string{children[0].ID, children[1].ID})
	childBMessages, err := archive.GetAllMessages(t.Context(), childBID)
	require.NoError(t, err)
	require.Len(t, childBMessages, 2)
	assert.Equal(t, "No issues found.", childBMessages[1].Content)
	starred, err := archive.ListSessions(t.Context(), db.SessionFilter{Starred: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, starred.Sessions, 1)
	assert.Equal(t, parentID, starred.Sessions[0].ID)
	assert.Zero(t, restarted.SyncAll(t.Context(), nil).Synced)
}

func TestCopilotSubagentLateConfirmationPreservesIdentityAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		withStart        bool
		initialStoreRows string
		confirmStoreRows string
		confirmLines     string
		followupStore    string
		followupLines    string
		wantChildOutput  int
		wantChildMsgs    int
	}{
		{
			name:             "idless start confirmed later by store",
			withStart:        true,
			initialStoreRows: `(1,'late',NULL,NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:01Z')`,
			confirmStoreRows: `(2,'late','child-a','spawn','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z')`,
			followupStore:    `(3,'late','child-a',NULL,'gpt-5.4',100,4,0,0,0,'2026-11-01T10:00:04Z')`,
			followupLines:    `{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"content":"Follow-up answer","model":"gpt-5.4","outputTokens":4}}` + "\n",
			wantChildOutput:  7,
			wantChildMsgs:    2,
		},
		{
			name:            "idless start confirmed later by transcript completion then resumed",
			withStart:       true,
			confirmLines:    `{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}` + "\n",
			followupLines:   `{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"toolCallId":"spawn-2"}}` + "\n" + `{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:06Z","data":{"parentToolCallId":"spawn-2","content":"Resumed answer","outputTokens":4}}` + "\n",
			wantChildOutput: 7,
			wantChildMsgs:   2,
		},
		{
			name:             "store parent-tool row confirmed later by agent_id row",
			withStart:        false,
			initialStoreRows: `(1,'late',NULL,NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:01Z'),(2,'late',NULL,'spawn','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z')`,
			confirmStoreRows: `(3,'late','child-a','spawn','gpt-5.4',100,5,0,0,0,'2026-11-01T10:00:04Z')`,
			followupStore:    `(4,'late',NULL,'spawn','gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:05Z')`,
			wantChildOutput:  10,
			wantChildMsgs:    1,
		},
		{
			name:             "store parent-tool row without start confirmed later by transcript agentId",
			withStart:        false,
			initialStoreRows: `(1,'late',NULL,NULL,'gpt-5.4',100,2,0,0,0,'2026-11-01T10:00:01Z'),(2,'late',NULL,'spawn','gpt-5.4',100,3,0,0,0,'2026-11-01T10:00:03Z')`,
			confirmLines:     `{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}` + "\n",
			followupLines:    `{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"spawn","content":"Follow-up answer","model":"gpt-5.4","outputTokens":4}}` + "\n",
			wantChildOutput:  7,
			wantChildMsgs:    2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			storePath := filepath.Join(root, "session-store.db")
			var store *sql.DB
			if tc.initialStoreRows != "" || tc.confirmStoreRows != "" || tc.followupStore != "" {
				var err error
				store, err = sql.Open("sqlite3", storePath)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('late');`)
				require.NoError(t, err)
				if tc.initialStoreRows != "" {
					_, err = store.ExecContext(t.Context(),
						`INSERT INTO assistant_usage_events VALUES `+tc.initialStoreRows)
					require.NoError(t, err)
				}
			}

			path := filepath.Join(root, "session-state", "late", "events.jsonl")
			initial := `{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"late"}}` + "\n" +
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":2,"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}` + "\n"
			if tc.withStart {
				initial += `{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore","agentDisplayName":"module-explorer","model":"gpt-5.4"}}` + "\n"
			}
			initial += `{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn","content":"First answer","model":"gpt-5.4","outputTokens":3}}` + "\n"
			dbtest.WriteTestFile(t, path, []byte(initial))

			archive := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			const (
				parentID = "copilot:late"
				childID  = "copilot:late:agent:child-a"
			)

			// Sync 1: before any agentId is observed, no synthetic child session is created.
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			children, err := archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			assert.Empty(t, children, "no synthetic tool-based child session before agentId is observed")

			parentName := "Kept parent note"
			require.NoError(t, archive.RenameSession(t.Context(), parentID, &parentName))

			// Sync 2: once agentId arrives, the child splits cleanly under child-a.
			if tc.confirmStoreRows != "" {
				_, err = store.ExecContext(t.Context(),
					`INSERT INTO assistant_usage_events VALUES `+tc.confirmStoreRows)
				require.NoError(t, err)
			}
			if tc.confirmLines != "" {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(tc.confirmLines)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			children, err = archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 1)
			assert.Equal(t, childID, children[0].ID)

			// Record user curation on the child, then sync follow-up activity / resumes.
			childName := "Kept child note"
			require.NoError(t, archive.RenameSession(t.Context(), childID, &childName))
			_, err = archive.StarSession(t.Context(), childID)
			require.NoError(t, err)

			if tc.followupStore != "" {
				_, err = store.ExecContext(t.Context(),
					`INSERT INTO assistant_usage_events VALUES `+tc.followupStore)
				require.NoError(t, err)
			}
			if tc.followupLines != "" {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(tc.followupLines)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

			children, err = archive.GetChildSessions(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, children, 1, "subsequent updates and resumes must keep one child")
			assert.Equal(t, childID, children[0].ID)

			parent, err := archive.GetSessionFull(t.Context(), parentID)
			require.NoError(t, err)
			require.NotNil(t, parent)
			assert.Equal(t, &parentName, parent.DisplayName)

			child, err := archive.GetSessionFull(t.Context(), childID)
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.Equal(t, &childName, child.DisplayName, "child rename must survive follow-up syncs")
			if tc.withStart {
				require.NotNil(t, child.SessionName)
				assert.Equal(t, "module-explorer", *child.SessionName, "native child title must survive resumes omitting display name")
				assert.Equal(t, "explore", child.AgentLabel)
			}

			starred, err := archive.ListStarredSessionIDs(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []string{childID}, starred, "child star must survive follow-up syncs")

			parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
			require.NoError(t, err)
			require.Len(t, parentMsgs, 1)
			require.Len(t, parentMsgs[0].ToolCalls, 1)
			assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID)

			childMsgs, err := archive.GetAllMessages(t.Context(), childID)
			require.NoError(t, err)
			require.Len(t, childMsgs, tc.wantChildMsgs)
			assert.Equal(t, "First answer", childMsgs[0].Content)
			if tc.wantChildMsgs > 1 {
				assert.Equal(t, "gpt-5.4", childMsgs[1].Model, "resumed message without explicit model must inherit prior child model")
			}

			parentUsage, err := archive.GetSessionUsage(t.Context(), parentID, true)
			require.NoError(t, err)
			require.NotNil(t, parentUsage)
			assert.Equal(t, 2, parentUsage.TotalOutputTokens)

			childUsage, err := archive.GetSessionUsage(t.Context(), childID, true)
			require.NoError(t, err)
			require.NotNil(t, childUsage)
			assert.Equal(t, tc.wantChildOutput, childUsage.TotalOutputTokens)
		})
	}
}

func TestCopilotSubagentMixedOwnershipUsageAnalytics(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-state", "mixed", "events.jsonl")
	transcript := strings.Join([]string{
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"mixed"}}`,
		`{"type":"session.model_change","timestamp":"2026-11-01T10:00:00Z","data":{"newModel":"gpt-5.4"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","outputTokens":40,"toolRequests":[{"name":"task","toolCallId":"call-a"},{"name":"task","toolCallId":"call-u"}]}}`,
		`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","agentId":"child-a","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","agentId":"child-a","data":{"parentToolCallId":"call-a","content":"Identified child","outputTokens":50}}`,
		`{"type":"subagent.started","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"call-u","agentName":"helper","model":"claude-haiku-4.5"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-u","content":"Unidentified child","outputTokens":30}}`,
		`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:06Z","data":{"totalNanoAiu":15000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":40}},"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":50}},"claude-haiku-4.5":{"usage":{"inputTokens":150,"outputTokens":30}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":200,"outputTokens":40}}}}}}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, path, []byte(transcript))

	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 200, daily.Totals.InputTokens)
	assert.Equal(t, 120, daily.Totals.OutputTokens, "daily analytics must include parent, identified child, and unidentified child output")

	require.Len(t, daily.Daily, 1)
	byModel := make(map[string]int, len(daily.Daily[0].ModelBreakdowns))
	for _, b := range daily.Daily[0].ModelBreakdowns {
		byModel[b.ModelName] = b.OutputTokens
	}
	assert.Equal(t, map[string]int{
		"gpt-5.4":           40,
		"claude-haiku-4-5":  30,
		"claude-sonnet-4-6": 50,
	}, byModel)

	parentUsage, err := archive.GetSessionUsage(t.Context(), "copilot:mixed", true)
	require.NoError(t, err)
	require.NotNil(t, parentUsage)
	assert.Equal(t, 70, parentUsage.TotalOutputTokens)

	childUsage, err := archive.GetSessionUsage(t.Context(), "copilot:mixed:agent:child-a", true)
	require.NoError(t, err)
	require.NotNil(t, childUsage)
	assert.Equal(t, 50, childUsage.TotalOutputTokens)

	total, err := archive.GetSessionUsageTotal(t.Context(), "copilot:mixed")
	require.NoError(t, err)
	require.NotNil(t, total)
	assert.Equal(t, parser.SubagentScopeIncluded, total.SubagentScope)
	assert.Len(t, total.Models, 3)
}

func TestCopilotSubagentPersistsStoreOwnershipAcrossStoreLoss(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	createStore := func(rowsSQL string) {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			err := os.Remove(storePath + suffix)
			if err != nil && !os.IsNotExist(err) {
				require.NoError(t, err)
			}
		}
		store, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('storeloss');`)
		require.NoError(t, err)
		if rowsSQL != "" {
			_, err = store.ExecContext(t.Context(),
				`INSERT INTO assistant_usage_events VALUES `+rowsSQL)
			require.NoError(t, err)
		}
		require.NoError(t, store.Close())
	}

	createStore(
		`(1,'storeloss',NULL,NULL,'gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:01Z'),` +
			`(2,'storeloss','child-a','call-a','gpt-5.4',150,30,0,0,0,'2026-11-01T10:00:03Z')`,
	)

	path := filepath.Join(root, "session-state", "storeloss", "events.jsonl")
	initial := strings.Join([]string{
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"storeloss"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":20,"toolRequests":[{"name":"task","toolCallId":"call-a"},{"name":"task","toolCallId":"call-u"}]}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Store-owned child","model":"gpt-5.4","outputTokens":30}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:04Z","data":{"parentToolCallId":"call-u","content":"Never-observed child","model":"gpt-5.4","outputTokens":15}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, path, []byte(initial))

	archive := dbtest.OpenTestDB(t)
	newEngine := func() *agentsync.Engine {
		eng := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)
		return eng
	}
	engine := newEngine()

	const (
		parentID = "copilot:storeloss"
		childID  = "copilot:storeloss:agent:child-a"
	)

	// Sync 1: store identifies child-a for call-a; call-u stays flattened on parent.
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	children, err := archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, childID, children[0].ID)

	childName := "Store-owned investigator"
	require.NoError(t, archive.RenameSession(t.Context(), childID, &childName))
	_, err = archive.StarSession(t.Context(), childID)
	require.NoError(t, err)

	// Sync 2: delete session-store.db completely and resync.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := os.Remove(storePath + suffix)
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	children, err = archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 1, "store deletion must not drop confirmed child or split call-u")
	assert.Equal(t, childID, children[0].ID)

	parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 2, "parent must keep only its own message plus never-observed call-u")
	assert.Equal(t, "Main turn", parentMsgs[0].Content)
	assert.Equal(t, "Never-observed child", parentMsgs[1].Content)
	require.Len(t, parentMsgs[0].ToolCalls, 2)
	assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID)
	assert.Empty(t, parentMsgs[0].ToolCalls[1].SubagentSessionID)

	childMsgs, err := archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	require.Len(t, childMsgs, 1)
	assert.Equal(t, "Store-owned child", childMsgs[0].Content)

	parentUsage, err := archive.GetSessionUsage(t.Context(), parentID, true)
	require.NoError(t, err)
	require.NotNil(t, parentUsage)
	assert.Equal(t, 35, parentUsage.TotalOutputTokens, "parent must not duplicate child-a output")

	childUsage, err := archive.GetSessionUsage(t.Context(), childID, true)
	require.NoError(t, err)
	require.NotNil(t, childUsage)
	assert.Equal(t, 30, childUsage.TotalOutputTokens)

	// Sync 3: replace session-store.db without child-a, append to transcript, and
	// run a cold Engine to confirm ownership persists across restarts.
	createStore(`(1,'storeloss',NULL,NULL,'gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:01Z')`)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-a","content":"Follow-up after store replacement","model":"gpt-5.4","outputTokens":10}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	coldEngine := newEngine()
	require.Zero(t, coldEngine.SyncAll(t.Context(), nil).Failed)

	children, err = archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, childID, children[0].ID)

	child, err := archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, &childName, child.DisplayName, "child rename must survive store replacement and restart")

	starred, err := archive.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{childID}, starred, "child star must survive store replacement and restart")

	parentMsgs, err = archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 2)

	childMsgs, err = archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	require.Len(t, childMsgs, 2)
	assert.Equal(t, "Follow-up after store replacement", childMsgs[1].Content)

	parentUsage, err = archive.GetSessionUsage(t.Context(), parentID, true)
	require.NoError(t, err)
	require.NotNil(t, parentUsage)
	assert.Equal(t, 35, parentUsage.TotalOutputTokens)

	childUsage, err = archive.GetSessionUsage(t.Context(), childID, true)
	require.NoError(t, err)
	require.NotNil(t, childUsage)
	assert.Equal(t, 40, childUsage.TotalOutputTokens)

	// Sync 4: delete session-store.db again and run a full archive rebuild
	// (ResyncAll) to verify ownership is read from the original archive rather
	// than the empty replacement DB, keeping transcripts and usage unduplicated.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := os.Remove(storePath + suffix)
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}
	resyncStats := newEngine().ResyncAll(t.Context(), nil)
	require.Zero(t, resyncStats.Failed)
	require.False(t, resyncStats.Aborted)

	children, err = archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, childID, children[0].ID)

	child, err = archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Equal(t, &childName, child.DisplayName, "child rename must survive ResyncAll after store loss")

	starred, err = archive.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{childID}, starred, "child star must survive ResyncAll after store loss")

	parentMsgs, err = archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 2, "ResyncAll must not duplicate child-a messages onto parent")

	childMsgs, err = archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	require.Len(t, childMsgs, 2)

	parentUsage, err = archive.GetSessionUsage(t.Context(), parentID, true)
	require.NoError(t, err)
	require.NotNil(t, parentUsage)
	assert.Equal(t, 35, parentUsage.TotalOutputTokens)

	childUsage, err = archive.GetSessionUsage(t.Context(), childID, true)
	require.NoError(t, err)
	require.NotNil(t, childUsage)
	assert.Equal(t, 40, childUsage.TotalOutputTokens)

	daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 75, daily.Totals.OutputTokens, "daily analytics must count parent and child output exactly once after ResyncAll")
}

func TestCopilotSubagentStoreOnlyChildPreservesSplitShutdownAcrossStoreLoss(t *testing.T) {
	for _, tc := range []struct {
		name           string
		parentToolExpr string
	}{
		{name: "with parent_tool_call_id", parentToolExpr: `'call-a'`},
		{name: "without parent_tool_call_id", parentToolExpr: `NULL`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			storePath := filepath.Join(root, "session-store.db")
			store, err := sql.Open("sqlite3", storePath)
			require.NoError(t, err)
			_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('storeonly');
INSERT INTO assistant_usage_events VALUES
  (1,'storeonly',NULL,NULL,'gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:01Z'),
  (2,'storeonly','child-a',`+tc.parentToolExpr+`,'claude-sonnet-4.6',250,50,0,0,0,'2026-11-01T10:00:02Z');`)
			require.NoError(t, err)
			require.NoError(t, store.Close())

			path := filepath.Join(root, "session-state", "storeonly", "events.jsonl")
			transcript := strings.Join([]string{
				`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"storeonly"}}`,
				`{"type":"session.model_change","timestamp":"2026-11-01T10:00:00Z","data":{"newModel":"gpt-5.4"}}`,
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","outputTokens":20,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
				`{"type":"session.shutdown","timestamp":"2026-11-01T10:00:03Z","data":{"totalNanoAiu":10000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":20}},"claude-sonnet-4.6":{"usage":{"inputTokens":250,"outputTokens":50}}},"agentMetrics":{"main":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":20}}}}}}}`,
			}, "\n") + "\n"
			dbtest.WriteTestFile(t, path, []byte(transcript))

			archive := dbtest.OpenTestDB(t)
			newEngine := func() *agentsync.Engine {
				eng := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
					Machine:   "local",
				})
				t.Cleanup(eng.Close)
				return eng
			}

			const (
				parentID = "copilot:storeonly"
				childID  = "copilot:storeonly:agent:child-a"
			)

			assertAnalytics := func(phase string) {
				t.Helper()
				parentUsage, err := archive.GetSessionUsage(t.Context(), parentID, true)
				require.NoError(t, err)
				require.NotNil(t, parentUsage)
				assert.Equal(t, 20, parentUsage.TotalOutputTokens, "%s: parent must keep parent-only output", phase)

				childUsage, err := archive.GetSessionUsage(t.Context(), childID, true)
				require.NoError(t, err)
				require.NotNil(t, childUsage)
				assert.Equal(t, 50, childUsage.TotalOutputTokens, "%s: archived child must keep its usage", phase)

				daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
					From:     "2026-11-01",
					To:       "2026-11-01",
					Timezone: "UTC",
				})
				require.NoError(t, err)
				assert.Equal(t, 70, daily.Totals.OutputTokens, "%s: daily analytics must not double-count inclusive shutdown totals", phase)
				require.Len(t, daily.Daily, 1)
				byModel := make(map[string]int, len(daily.Daily[0].ModelBreakdowns))
				for _, b := range daily.Daily[0].ModelBreakdowns {
					byModel[b.ModelName] = b.OutputTokens
				}
				assert.Equal(t, map[string]int{
					"gpt-5.4":           20,
					"claude-sonnet-4-6": 50,
				}, byModel, "%s: per-model breakdown must match without double-counting", phase)

				total, err := archive.GetSessionUsageTotal(t.Context(), parentID)
				require.NoError(t, err)
				require.NotNil(t, total)
				assert.Equal(t, parser.SubagentScopeIncluded, total.SubagentScope)
			}

			// Sync 1: import parent and store-only child.
			engine := newEngine()
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			assertAnalytics("initial sync")

			// Sync 2: remove session-store.db and resync; inclusive shutdown must
			// stay non-additive so archived child-a is not double-counted.
			for _, suffix := range []string{"", "-wal", "-shm"} {
				err := os.Remove(storePath + suffix)
				if err != nil && !os.IsNotExist(err) {
					require.NoError(t, err)
				}
			}
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			assertAnalytics("after store deletion")

			// Sync 3: full rebuild (ResyncAll) with store still missing.
			resyncStats := newEngine().ResyncAll(t.Context(), nil)
			require.Zero(t, resyncStats.Failed)
			require.False(t, resyncStats.Aborted)
			assertAnalytics("after ResyncAll with store missing")
		})
	}
}

func TestCopilotSubagentRestoreMissingSourceWithoutStorePreservesOwnership(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('restored');
INSERT INTO assistant_usage_events VALUES
  (1,'restored',NULL,NULL,'gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:01Z'),
  (2,'restored','child-a','call-a','gpt-5.4',150,30,0,0,0,'2026-11-01T10:00:03Z');`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	path := filepath.Join(root, "session-state", "restored", "events.jsonl")
	transcript := strings.Join([]string{
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"restored"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":20,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Store-identified child","model":"gpt-5.4","outputTokens":30}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, path, []byte(transcript))

	archive := dbtest.OpenTestDB(t)
	newEngine := func() *agentsync.Engine {
		eng := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)
		return eng
	}

	const (
		parentID = "copilot:restored"
		childID  = "copilot:restored:agent:child-a"
	)

	// 1. Initial sync discovers store-only ownership and creates child-a.
	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)
	childName := "Restored child"
	require.NoError(t, archive.RenameSession(t.Context(), childID, &childName))
	_, err = archive.StarSession(t.Context(), childID)
	require.NoError(t, err)

	// 2. Both transcript and store disappear; reconcile marks sessions source_missing_at.
	require.NoError(t, os.Remove(path))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := os.Remove(storePath + suffix)
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}
	require.NoError(t, newEngine().ReconcileWatchRoots(t.Context(), []string{root}, false))

	parentMissing, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parentMissing)
	require.NotNil(t, parentMissing.SourceMissingAt, "missing transcript must be marked source_missing_at")
	childMissing, err := archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, childMissing)
	require.NotNil(t, childMissing.SourceMissingAt, "missing child must be marked source_missing_at")

	// 3. Cold engine restart after transcript is restored without session-store.db.
	dbtest.WriteTestFile(t, path, []byte(transcript))
	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)

	parentRestored, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parentRestored)
	assert.Nil(t, parentRestored.SourceMissingAt, "restored transcript must clear source_missing_at")

	childRestored, err := archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, childRestored)
	assert.Nil(t, childRestored.SourceMissingAt)
	assert.Equal(t, &childName, childRestored.DisplayName)

	starred, err := archive.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{childID}, starred)

	parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 1, "restoring without store must not duplicate child messages onto parent")
	require.Len(t, parentMsgs[0].ToolCalls, 1)
	assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID)

	childMsgs, err := archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	require.Len(t, childMsgs, 1)
	assert.Equal(t, "Store-identified child", childMsgs[0].Content)

	daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 50, daily.Totals.OutputTokens, "restored transcript must not double-count child output")
}

func TestCopilotSubagentUpgradeHonorsPreUpgradeTrashAndExclusion(t *testing.T) {
	writeSubagentConversation := func(t *testing.T, root, convID string) string {
		t.Helper()
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		transcript := strings.Join([]string{
			fmt.Sprintf(`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":%q}}`, convID),
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":20,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Child turn","outputTokens":50}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))
		return path
	}

	t.Run("trashed pre-212 root does not resurrect children until restored", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "trashed-conv"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := writeSubagentConversation(t, root, convID)

		archive := dbtest.OpenTestDB(t)
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{
			ID:        parentID,
			Project:   "proj",
			Machine:   "local",
			Agent:     "copilot",
			FilePath:  &path,
			FileSize:  new(int64(1)),
			FileMtime: new(int64(1)),
		}))
		require.NoError(t, archive.SetSessionDataVersion(t.Context(), parentID, 211))
		require.NoError(t, archive.SoftDeleteSession(t.Context(), parentID))

		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		// Upgrade sync must keep the trashed root trashed and must not create child-a.
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parent, err := archive.GetSessionFull(t.Context(), parentID)
		require.NoError(t, err)
		require.NotNil(t, parent)
		assert.NotNil(t, parent.DeletedAt)

		child, err := archive.GetSessionFull(t.Context(), childID)
		require.NoError(t, err)
		assert.Nil(t, child, "trashed pre-212 Copilot root must not resurrect subagent children")

		daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
			From:     "2026-11-01",
			To:       "2026-11-01",
			Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Zero(t, daily.Totals.OutputTokens)

		// Restoring the root from trash lets both root and child import on the next sync.
		restored, err := archive.RestoreSession(t.Context(), parentID)
		require.NoError(t, err)
		assert.Equal(t, int64(1), restored)

		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parent, err = archive.GetSessionFull(t.Context(), parentID)
		require.NoError(t, err)
		require.NotNil(t, parent)
		assert.Nil(t, parent.DeletedAt)

		child, err = archive.GetSessionFull(t.Context(), childID)
		require.NoError(t, err)
		require.NotNil(t, child, "restoring trashed root must allow children to import")
		assert.Nil(t, child.DeletedAt)
	})

	t.Run("permanently deleted pre-212 root keeps children excluded", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "deleted-conv"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := writeSubagentConversation(t, root, convID)

		archive := dbtest.OpenTestDB(t)
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{
			ID:        parentID,
			Project:   "proj",
			Machine:   "local",
			Agent:     "copilot",
			FilePath:  &path,
			FileSize:  new(int64(1)),
			FileMtime: new(int64(1)),
		}))
		require.NoError(t, archive.SetSessionDataVersion(t.Context(), parentID, 211))
		require.NoError(t, archive.SoftDeleteSession(t.Context(), parentID))
		require.NoError(t, archive.DeleteSession(t.Context(), parentID))

		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parent, err := archive.GetSessionFull(t.Context(), parentID)
		require.NoError(t, err)
		assert.Nil(t, parent)

		child, err := archive.GetSessionFull(t.Context(), childID)
		require.NoError(t, err)
		assert.Nil(t, child, "permanently deleted pre-212 Copilot root must not resurrect subagent children")

		daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
			From:     "2026-11-01",
			To:       "2026-11-01",
			Timezone: "UTC",
		})
		require.NoError(t, err)
		assert.Zero(t, daily.Totals.OutputTokens)

		// Verify remote-prefixed Copilot exclusions also cover children without
		// matching unrelated conversations or non-Copilot agents.
		const remoteParent = "devbox~copilot:remote-conv"
		require.NoError(t, archive.UpsertSession(t.Context(), db.Session{
			ID:      remoteParent,
			Project: "proj",
			Machine: "devbox",
			Agent:   "copilot",
		}))
		require.NoError(t, archive.SoftDeleteSession(t.Context(), remoteParent))
		assert.True(t, archive.IsSessionTrashed(t.Context(), remoteParent+":agent:child-a"))
		assert.False(t, archive.IsSessionTrashed(t.Context(), "devbox~copilot:other:agent:child-a"))
		assert.False(t, archive.IsSessionTrashed(t.Context(), "claude:remote-conv:agent:child-a"))

		require.NoError(t, archive.DeleteSession(t.Context(), remoteParent))
		assert.True(t, archive.IsSessionExcluded(t.Context(), remoteParent+":agent:child-a"))
		assert.False(t, archive.IsSessionExcluded(t.Context(), "devbox~copilot:other:agent:child-a"))
		assert.False(t, archive.IsSessionExcluded(t.Context(), "claude:remote-conv:agent:child-a"))
	})
}

func TestCopilotSubagentResolvedLateStartDoesNotReparse(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('resolved-late');
INSERT INTO assistant_usage_events VALUES
  (1,'resolved-late',NULL,NULL,'gpt-5.4',100,10,0,0,0,'2026-11-01T10:00:01Z'),
  (2,'resolved-late','child-a','spawn','gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:03Z');`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	path := filepath.Join(root, "session-state", "resolved-late", "events.jsonl")
	transcript := strings.Join([]string{
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"resolved-late"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"spawn"}]}}`,
		`{"type":"subagent.started","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"spawn","agentName":"explore","model":"gpt-5.4"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"spawn","content":"Child","model":"gpt-5.4","outputTokens":20}}`,
		`{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"spawn","agentName":"explore"}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, path, []byte(transcript))

	archive := dbtest.OpenTestDB(t)
	newEngine := func() *agentsync.Engine {
		eng := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)
		return eng
	}

	engine := newEngine()
	first := engine.SyncAll(t.Context(), nil)
	require.Zero(t, first.Failed)
	assert.Equal(t, 2, first.Synced)

	// Reusing the warm engine recomputes the fingerprint from cached KnownCallIDs
	// instead of short-circuiting through cold restore, so any mismatch between
	// Fingerprint and Parse fails the test.
	second := engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	assert.Zero(t, second.Synced, "transcript-resolved child must not cause fingerprint mismatch or reparse loop")
	assert.Equal(t, 1, second.Skipped)

	third := newEngine().SyncAll(t.Context(), nil)
	require.Zero(t, third.Failed)
	assert.Zero(t, third.Synced, "cold engine must also skip unchanged transcript-resolved session")
	assert.Equal(t, 1, third.Skipped)
}

func TestCopilotSubagentManyUnresolvedSpawnsSurviveStoreDeletion(t *testing.T) {
	const childCount = 70
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('many-unresolved');`)
	require.NoError(t, err)

	tx, err := store.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(),
		`INSERT INTO assistant_usage_events VALUES (1,'many-unresolved',NULL,NULL,'gpt-5.4',100,10,0,0,0,'2026-11-01T10:00:01Z')`)
	require.NoError(t, err)

	var lines strings.Builder
	lines.WriteString(`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"many-unresolved"}}` + "\n")
	lines.WriteString(`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main","model":"gpt-5.4","outputTokens":10}}` + "\n")
	for i := range childCount {
		callID := fmt.Sprintf("call-%03d", i)
		agentID := fmt.Sprintf("child-%03d", i)
		fmt.Fprintf(&lines, `{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"parentToolCallId":%q,"content":"Child %03d","model":"gpt-5.4","outputTokens":2}}`+"\n", callID, i)
		_, err = tx.ExecContext(t.Context(),
			`INSERT INTO assistant_usage_events VALUES (?,'many-unresolved',?,?,'gpt-5.4',10,2,0,0,0,'2026-11-01T10:00:02Z')`,
			i+2, agentID, callID,
		)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, store.Close())

	path := filepath.Join(root, "session-state", "many-unresolved", "events.jsonl")
	dbtest.WriteTestFile(t, path, []byte(lines.String()))

	archive := dbtest.OpenTestDB(t)
	newEngine := func() *agentsync.Engine {
		eng := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)
		return eng
	}

	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)

	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := os.Remove(storePath + suffix)
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}
	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)

	parentMsgs, err := archive.GetAllMessages(t.Context(), "copilot:many-unresolved")
	require.NoError(t, err)
	assert.Len(t, parentMsgs, 1, "parent must not duplicate any of the 70 children after store deletion")

	children, err := archive.GetChildSessions(t.Context(), "copilot:many-unresolved")
	require.NoError(t, err)
	assert.Len(t, children, childCount)

	daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 10+childCount*2, daily.Totals.OutputTokens, "daily analytics must attribute parent and all 70 children exactly once")
}

func TestCopilotSubagentStoreFirstDelayedReplyAndTaskLinkSurviveStoreDeletion(t *testing.T) {
	root := t.TempDir()
	storePath := filepath.Join(root, "session-store.db")
	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('storefirst');
INSERT INTO assistant_usage_events VALUES
  (1,'storefirst',NULL,NULL,'gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:01Z'),
  (2,'storefirst','child-a','call-a','gpt-5.4',150,30,0,0,0,'2026-11-01T10:00:02Z');`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Transcript initially has only the parent task call — no child reply or
	// subagent.* event has arrived yet.
	path := filepath.Join(root, "session-state", "storefirst", "events.jsonl")
	initial := strings.Join([]string{
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"storefirst"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":20,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, path, []byte(initial))

	archive := dbtest.OpenTestDB(t)
	newEngine := func() *agentsync.Engine {
		eng := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(eng.Close)
		return eng
	}

	const (
		parentID = "copilot:storefirst"
		childID  = "copilot:storefirst:agent:child-a"
	)

	// Sync 1: store identifies child-a for call-a before any child reply exists.
	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)

	parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 1)
	require.Len(t, parentMsgs[0].ToolCalls, 1)
	assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID)

	// Delete session-store.db completely before any child reply arrives.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := os.Remove(storePath + suffix)
		if err != nil && !os.IsNotExist(err) {
			require.NoError(t, err)
		}
	}

	// Sync 2 (cold engine + ResyncAll): task link to child-a must survive even
	// without any child messages in events.jsonl.
	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)
	resyncStats := newEngine().ResyncAll(t.Context(), nil)
	require.Zero(t, resyncStats.Failed)
	require.False(t, resyncStats.Aborted)

	parentMsgs, err = archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 1)
	require.Len(t, parentMsgs[0].ToolCalls, 1)
	assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID,
		"parent task call must retain child link after store deletion and ResyncAll")

	// Append a delayed child reply that carries parentToolCallId without agentId.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-a","content":"Delayed child reply","model":"gpt-5.4","outputTokens":40}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Sync 3 (cold engine, store still deleted): delayed reply must route to
	// child-a without misattribution or double-counting.
	require.Zero(t, newEngine().SyncAll(t.Context(), nil).Failed)

	parentMsgs, err = archive.GetAllMessages(t.Context(), parentID)
	require.NoError(t, err)
	require.Len(t, parentMsgs, 1, "delayed reply must not be attributed to parent")
	require.Len(t, parentMsgs[0].ToolCalls, 1)
	assert.Equal(t, childID, parentMsgs[0].ToolCalls[0].SubagentSessionID)

	childMsgs, err := archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	require.Len(t, childMsgs, 1)
	assert.Equal(t, "Delayed child reply", childMsgs[0].Content)

	parentUsage, err := archive.GetSessionUsage(t.Context(), parentID, true)
	require.NoError(t, err)
	require.NotNil(t, parentUsage)
	assert.Equal(t, 20, parentUsage.TotalOutputTokens)

	childUsage, err := archive.GetSessionUsage(t.Context(), childID, true)
	require.NoError(t, err)
	require.NotNil(t, childUsage)
	assert.Equal(t, 40, childUsage.TotalOutputTokens)

	daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 60, daily.Totals.OutputTokens)
}

func TestCopilotSubagentParentTrashAndDeleteCascadeToChildren(t *testing.T) {
	root := t.TempDir()
	const (
		convID   = "cascade-conv"
		parentID = "copilot:" + convID
		childID  = parentID + ":agent:child-a"
	)
	path := filepath.Join(root, "session-state", convID, "events.jsonl")
	initial := strings.Join([]string{
		`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"cascade-conv"}}`,
		`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":20,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
		`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
		`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Child turn 1","outputTokens":50}}`,
	}, "\n") + "\n"
	dbtest.WriteTestFile(t, path, []byte(initial))

	archive := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	// 1. SoftDeleteSession(parent) cascades to already-split child-a.
	require.NoError(t, archive.SoftDeleteSession(t.Context(), parentID))

	parent, err := archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.NotNil(t, parent.DeletedAt)

	child, err := archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.NotNil(t, child.DeletedAt, "trashing Copilot parent must also trash stored :agent: children")

	children, err := archive.GetChildSessions(t.Context(), parentID)
	require.NoError(t, err)
	assert.Empty(t, children)

	daily, err := archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Zero(t, daily.Totals.OutputTokens)

	// Appending while trashed must not resurrect or update either row.
	appendLine := func(line string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(line + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	appendLine(`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"parentToolCallId":"call-a","content":"Child turn 2","outputTokens":10}}`)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	child, err = archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.NotNil(t, child.DeletedAt)
	childMsgs, err := archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	assert.Len(t, childMsgs, 1, "trashed child must not ingest updates while trashed")

	// 2. RestoreSession(parent) restores both parent and child-a and picks up changes.
	restored, err := archive.RestoreSession(t.Context(), parentID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), restored)

	child, err = archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Nil(t, child.DeletedAt, "restoring Copilot parent must restore cascaded :agent: children")

	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	childMsgs, err = archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	assert.Len(t, childMsgs, 2, "restored child must sync changes appended while trashed")

	// 3. Batch SoftDeleteSessions(parent) also cascades; restoring only child-a
	// lets child-a continue updating while parent stays trashed.
	trashedCount, err := archive.SoftDeleteSessions(t.Context(), []string{parentID})
	require.NoError(t, err)
	assert.Equal(t, 2, trashedCount)

	_, err = archive.RestoreSession(t.Context(), childID)
	require.NoError(t, err)
	assert.False(t, archive.IsSessionTrashed(t.Context(), childID),
		"explicitly restored child must not stay frozen by trashed parent")

	appendLine(`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:05Z","data":{"parentToolCallId":"call-a","content":"Child turn 3","outputTokens":15}}`)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	childMsgs, err = archive.GetAllMessages(t.Context(), childID)
	require.NoError(t, err)
	assert.Len(t, childMsgs, 3, "explicitly restored child must keep syncing")

	parent, err = archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.NotNil(t, parent.DeletedAt)

	_, err = archive.RestoreSession(t.Context(), parentID)
	require.NoError(t, err)

	// 4. Trashing only child-a leaves parent active.
	require.NoError(t, archive.SoftDeleteSession(t.Context(), childID))
	parent, err = archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Nil(t, parent.DeletedAt, "trashing a single child must leave parent active")
	_, err = archive.RestoreSession(t.Context(), childID)
	require.NoError(t, err)

	// 5. Permanently deleting parent immediately deletes stored child-a too.
	require.NoError(t, archive.DeleteSession(t.Context(), parentID))

	parent, err = archive.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	assert.Nil(t, parent)

	child, err = archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	assert.Nil(t, child, "permanently deleting Copilot parent must delete stored :agent: children immediately")

	daily, err = archive.GetDailyUsage(t.Context(), db.UsageFilter{
		From:     "2026-11-01",
		To:       "2026-11-01",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Zero(t, daily.Totals.OutputTokens)

	// Subsequent sync must not resurrect either row.
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	child, err = archive.GetSessionFull(t.Context(), childID)
	require.NoError(t, err)
	assert.Nil(t, child)
}

func TestCopilotSubagentSplitPreservesPinsAndNotes(t *testing.T) {
	t.Run("data version 212 upgrade transfers pins and notes to child sessions", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "pin-upgrade"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-upgrade"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Done.","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Done.","outputTokens":20}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"parentToolCallId":"call-a","content":"Delegated analysis","outputTokens":30}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		_, err := archive.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: db.Session{
				ID:           parentID,
				Project:      "proj",
				Machine:      "local",
				Agent:        "copilot",
				FilePath:     &path,
				FileSize:     new(int64(1)),
				FileMtime:    new(int64(1)),
				MessageCount: 3,
			},
			Messages: []db.Message{
				{SessionID: parentID, Ordinal: 0, Role: "assistant", Content: "Done.", Timestamp: "2026-11-01T10:00:01Z"},
				{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "Done.", Timestamp: "2026-11-01T10:00:03Z"},
				{SessionID: parentID, Ordinal: 2, Role: "assistant", Content: "Delegated analysis", Timestamp: "2026-11-01T10:00:04Z"},
			},
			ReplaceMessages: true,
			DataVersion:     211,
		}})
		require.NoError(t, err)

		preMsgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		require.Len(t, preMsgs, 3)

		parentNote := "parent done note"
		childDupNote := "child done note"
		childUniqueNote := "child analysis note"
		_, err = archive.PinMessage(t.Context(), parentID, preMsgs[0].ID, &parentNote)
		require.NoError(t, err)
		_, err = archive.PinMessage(t.Context(), parentID, preMsgs[1].ID, &childDupNote)
		require.NoError(t, err)
		_, err = archive.PinMessage(t.Context(), parentID, preMsgs[2].ID, &childUniqueNote)
		require.NoError(t, err)

		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parentPins, err := archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		require.Len(t, parentPins, 1)
		require.NotNil(t, parentPins[0].Note)
		assert.Equal(t, parentNote, *parentPins[0].Note)

		childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		require.Len(t, childPins, 2)
		byOrdinal := make(map[int]string, len(childPins))
		for _, p := range childPins {
			require.NotNil(t, p.Note)
			byOrdinal[p.Ordinal] = *p.Note
		}
		assert.Equal(t, map[int]string{
			0: childDupNote,
			1: childUniqueNote,
		}, byOrdinal)
	})

	t.Run("later agentId confirmation via SyncPaths transfers pin and note", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "pin-late"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		initial := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-late"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main prompt","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Subagent answer before id","model":"gpt-5.4","outputTokens":25}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(initial))

		archive := dbtest.OpenTestDB(t)
		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		msgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		note := "pinned before ownership"
		_, err = archive.PinMessage(t.Context(), parentID, msgs[1].ID, &note)
		require.NoError(t, err)

		// Ownership arrives later; sync via single-file watcher path (SyncPaths).
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(`{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"call-a","agentName":"explore"}}` + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		engine.SyncPaths([]string{path})

		parentPins, err := archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		assert.Empty(t, parentPins)

		childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		require.Len(t, childPins, 1)
		require.NotNil(t, childPins[0].Note)
		assert.Equal(t, note, *childPins[0].Note)
		assert.Equal(t, 0, childPins[0].Ordinal)
	})

	t.Run("ResyncAll preserves pins and notes across split", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "pin-resync"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-resync"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Child finding","outputTokens":20}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		_, err := archive.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: db.Session{
				ID:           parentID,
				Project:      "proj",
				Machine:      "local",
				Agent:        "copilot",
				FilePath:     &path,
				FileSize:     new(int64(1)),
				FileMtime:    new(int64(1)),
				MessageCount: 2,
			},
			Messages: []db.Message{
				{SessionID: parentID, Ordinal: 0, Role: "assistant", Content: "Main turn", Timestamp: "2026-11-01T10:00:01Z"},
				{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "Child finding", Timestamp: "2026-11-01T10:00:03Z"},
			},
			ReplaceMessages: true,
			DataVersion:     211,
		}})
		require.NoError(t, err)

		preMsgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		note := "survives resync rebuild"
		_, err = archive.PinMessage(t.Context(), parentID, preMsgs[1].ID, &note)
		require.NoError(t, err)

		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		stats := engine.ResyncAll(t.Context(), nil)
		require.Zero(t, stats.Failed)
		require.False(t, stats.Aborted)

		childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		require.Len(t, childPins, 1)
		require.NotNil(t, childPins[0].Note)
		assert.Equal(t, note, *childPins[0].Note)
	})

	t.Run("child write failure rolls back parent replacement and keeps pins intact for retry", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "pin-fail"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-fail"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Child reply","outputTokens":20}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		_, err := archive.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: db.Session{
				ID:           parentID,
				Project:      "proj",
				Machine:      "local",
				Agent:        "copilot",
				FilePath:     &path,
				FileSize:     new(int64(1)),
				FileMtime:    new(int64(1)),
				MessageCount: 2,
			},
			Messages: []db.Message{
				{SessionID: parentID, Ordinal: 0, Role: "assistant", Content: "Main turn", Timestamp: "2026-11-01T10:00:01Z"},
				{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "Child reply", Timestamp: "2026-11-01T10:00:03Z"},
			},
			ReplaceMessages: true,
			DataVersion:     211,
		}})
		require.NoError(t, err)

		preMsgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		note := "must survive failed child write"
		_, err = archive.PinMessage(t.Context(), parentID, preMsgs[1].ID, &note)
		require.NoError(t, err)

		// Inject a child message write failure.
		require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `
				CREATE TRIGGER fail_child_insert
				BEFORE INSERT ON messages
				WHEN NEW.session_id = 'copilot:pin-fail:agent:child-a'
				BEGIN
					SELECT RAISE(ABORT, 'simulated child write failure');
				END`)
			return err
		}))

		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)

		stats := engine.SyncAll(t.Context(), nil)
		assert.Positive(t, stats.Failed)

		// Parent must still hold its pre-split messages and pin intact.
		parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		assert.Len(t, parentMsgs, 2)
		parentPins, err := archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		require.Len(t, parentPins, 1, "parent pin must survive rolled-back child failure")
		require.NotNil(t, parentPins[0].Note)
		assert.Equal(t, note, *parentPins[0].Note)

		// Remove the injected failure and retry: split completes and pin transfers.
		require.NoError(t, archive.Update(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `DROP TRIGGER fail_child_insert`)
			return err
		}))

		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parentPins, err = archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		assert.Empty(t, parentPins)

		childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		require.Len(t, childPins, 1)
		require.NotNil(t, childPins[0].Note)
		assert.Equal(t, note, *childPins[0].Note)
	})

	t.Run("upgrade preserves child pin when saved timestamp differs from v212 timestamp", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "pin-ts-drift"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		// v212 prefers occurredAt over timestamp when both exist, so a pre-212
		// archived reply can hold the older timestamp while the split child
		// message records occurredAt.
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-ts-drift"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"claude-sonnet-4.6"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","occurredAt":"2026-11-01T10:00:03.500Z","data":{"parentToolCallId":"call-a","content":"Forwarded child reply","outputTokens":20}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		_, err := archive.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: db.Session{
				ID:           parentID,
				Project:      "proj",
				Machine:      "local",
				Agent:        "copilot",
				FilePath:     &path,
				FileSize:     new(int64(1)),
				FileMtime:    new(int64(1)),
				MessageCount: 2,
			},
			Messages: []db.Message{
				{SessionID: parentID, Ordinal: 0, Role: "assistant", Content: "Main turn", Timestamp: "2026-11-01T10:00:01Z"},
				{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "Forwarded child reply", Timestamp: "2026-11-01T10:00:03Z"},
			},
			ReplaceMessages: true,
			DataVersion:     211,
		}})
		require.NoError(t, err)

		preMsgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		note := "pin survives changed timestamp"
		_, err = archive.PinMessage(t.Context(), parentID, preMsgs[1].ID, &note)
		require.NoError(t, err)

		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parentPins, err := archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		assert.Empty(t, parentPins)

		childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		require.Len(t, childPins, 1)
		require.NotNil(t, childPins[0].Note)
		assert.Equal(t, note, *childPins[0].Note)
	})

	t.Run("moving pinned child reply does not duplicate pin onto identical new parent reply", func(t *testing.T) {
		for _, mode := range []string{"sync", "atomic", "resync"} {
			t.Run(mode, func(t *testing.T) {
				root := t.TempDir()
				const (
					convID   = "pin-no-dup"
					parentID = "copilot:" + convID
					childID  = parentID + ":agent:child-a"
				)
				path := filepath.Join(root, "session-state", convID, "events.jsonl")
				initial := strings.Join([]string{
					`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-no-dup"}}`,
					`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main start","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
					`{"type":"assistant.message","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Done.","model":"gpt-5.4","outputTokens":20}}`,
				}, "\n") + "\n"
				dbtest.WriteTestFile(t, path, []byte(initial))

				archive := dbtest.OpenTestDB(t)
				engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
					Machine:   "local",
				})
				t.Cleanup(engine.Close)
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

				msgs, err := archive.GetAllMessages(t.Context(), parentID)
				require.NoError(t, err)
				require.Len(t, msgs, 2)
				note := "child only pin"
				_, err = archive.PinMessage(t.Context(), parentID, msgs[1].ID, &note)
				require.NoError(t, err)

				// Confirm child-a AND append a new parent reply with identical text
				// ("Done.") at a later timestamp.
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(strings.Join([]string{
					`{"type":"subagent.completed","agentId":"child-a","timestamp":"2026-11-01T10:00:04Z","data":{"toolCallId":"call-a","agentName":"explore"}}`,
					`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"content":"Done.","model":"gpt-5.4","outputTokens":5}}`,
				}, "\n") + "\n")
				require.NoError(t, err)
				require.NoError(t, f.Close())

				switch mode {
				case "sync":
					require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
				case "resync":
					stats := engine.ResyncAll(t.Context(), nil)
					require.Zero(t, stats.Failed)
					require.False(t, stats.Aborted)
				case "atomic":
					_, err := archive.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{
						{
							Session: db.Session{
								ID: parentID, Project: "proj", Machine: "local", Agent: "copilot",
								FilePath: &path, MessageCount: 2,
							},
							Messages: []db.Message{
								{SessionID: parentID, Ordinal: 0, Role: "assistant", Content: "Main start", Timestamp: "2026-11-01T10:00:01Z"},
								{SessionID: parentID, Ordinal: 1, Role: "assistant", Content: "Done.", Timestamp: "2026-11-01T10:00:05Z"},
							},
							ReplaceMessages: true,
							DataVersion:     db.CurrentDataVersion(),
						},
						{
							Session: db.Session{
								ID: childID, Project: "proj", Machine: "local", Agent: "copilot",
								FilePath: &path, ParentSessionID: &[]string{parentID}[0], MessageCount: 1,
							},
							Messages: []db.Message{
								{SessionID: childID, Ordinal: 0, Role: "assistant", Content: "Done.", Timestamp: "2026-11-01T10:00:03Z"},
							},
							ReplaceMessages: true,
							DataVersion:     db.CurrentDataVersion(),
						},
					})
					require.NoError(t, err)
				}

				parentPins, err := archive.ListPinnedMessages(t.Context(), parentID, "")
				require.NoError(t, err)
				assert.Empty(t, parentPins, "moved child pin must not duplicate onto identical parent reply")

				childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
				require.NoError(t, err)
				require.Len(t, childPins, 1)
				require.NotNil(t, childPins[0].Note)
				assert.Equal(t, note, *childPins[0].Note)
			})
		}
	})

	t.Run("usage-only refresh and parent append preserve parent pin when child has identical reply", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "pin-usage-refresh"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		storePath := filepath.Join(root, "session-store.db")
		store, err := sql.Open("sqlite3", storePath)
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(), `PRAGMA journal_mode=WAL;
CREATE TABLE sessions(id TEXT PRIMARY KEY);
CREATE TABLE assistant_usage_events(id INTEGER PRIMARY KEY, session_id TEXT, agent_id TEXT,
parent_tool_call_id TEXT, model TEXT, input_tokens INTEGER, output_tokens INTEGER,
cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, created_at TEXT);
CREATE INDEX usage_session ON assistant_usage_events(session_id, id);
INSERT INTO sessions VALUES ('pin-usage-refresh');
INSERT INTO assistant_usage_events VALUES
  (1,'pin-usage-refresh',NULL,NULL,'gpt-5.4',100,10,0,0,0,'2026-11-01T10:00:01Z'),
  (2,'pin-usage-refresh','child-a','call-a','gpt-5.4',100,20,0,0,0,'2026-11-01T10:00:01Z');`)
		require.NoError(t, err)

		// Parent and child share the exact same role, content, and timestamp.
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"pin-usage-refresh"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Done.","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:01Z","data":{"toolCallId":"call-a","agentName":"explore","model":"gpt-5.4"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:01Z","data":{"parentToolCallId":"call-a","content":"Done.","outputTokens":20}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		engine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "local",
		})
		t.Cleanup(engine.Close)
		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parentMsgs, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		require.Len(t, parentMsgs, 1)
		origParentMsgID := parentMsgs[0].ID

		note := "parent identical-reply pin"
		_, err = archive.PinMessage(t.Context(), parentID, origParentMsgID, &note)
		require.NoError(t, err)

		// 1. Usage-only store update must keep the unchanged parent message
		// rowid and its pin/note intact without duplicating onto child-a.
		_, err = store.ExecContext(t.Context(), `
INSERT INTO assistant_usage_events VALUES
  (3,'pin-usage-refresh',NULL,NULL,'gpt-5.4',50,5,0,0,0,'2026-11-01T10:00:02Z')`)
		require.NoError(t, err)
		require.NoError(t, store.Close())

		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parentMsgsAfterUsage, err := archive.GetAllMessages(t.Context(), parentID)
		require.NoError(t, err)
		require.Len(t, parentMsgsAfterUsage, 1)
		assert.Equal(t, origParentMsgID, parentMsgsAfterUsage[0].ID, "usage-only refresh must keep unchanged parent message row in place")

		parentPins, err := archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		require.Len(t, parentPins, 1, "usage-only refresh must preserve parent pin despite identical child message")
		require.NotNil(t, parentPins[0].Note)
		assert.Equal(t, note, *parentPins[0].Note)

		childPins, err := archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		assert.Empty(t, childPins)

		// 2. Strictly appending a new parent message must also preserve the
		// earlier parent pin even though child-a has an identical reply.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"content":"Follow-up","model":"gpt-5.4","outputTokens":8}}` + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

		parentPins, err = archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		require.Len(t, parentPins, 1, "strict parent append must preserve parent pin despite identical child message")
		require.NotNil(t, parentPins[0].Note)
		assert.Equal(t, note, *parentPins[0].Note)

		childPins, err = archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		assert.Empty(t, childPins)

		// 3. Full ResyncAll rebuild on the already-split conversation must also
		// preserve the parent pin despite the identical child message.
		resyncStats := engine.ResyncAll(t.Context(), nil)
		require.Zero(t, resyncStats.Failed)
		require.False(t, resyncStats.Aborted)

		parentPins, err = archive.ListPinnedMessages(t.Context(), parentID, "")
		require.NoError(t, err)
		require.Len(t, parentPins, 1, "ResyncAll on already-split conversation must preserve parent pin despite identical child message")
		require.NotNil(t, parentPins[0].Note)
		assert.Equal(t, note, *parentPins[0].Note)

		childPins, err = archive.ListPinnedMessages(t.Context(), childID, "")
		require.NoError(t, err)
		assert.Empty(t, childPins)
	})

	t.Run("single-session refresh preserves archived machine label for Copilot subagent family", func(t *testing.T) {
		root := t.TempDir()
		const (
			convID   = "machine-label"
			parentID = "copilot:" + convID
			childID  = parentID + ":agent:child-a"
		)
		path := filepath.Join(root, "session-state", convID, "events.jsonl")
		transcript := strings.Join([]string{
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"machine-label"}}`,
			`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"content":"Main turn","model":"gpt-5.4","outputTokens":10,"toolRequests":[{"name":"task","toolCallId":"call-a"}]}}`,
			`{"type":"subagent.started","agentId":"child-a","timestamp":"2026-11-01T10:00:02Z","data":{"toolCallId":"call-a","agentName":"explore","model":"gpt-5.4"}}`,
			`{"type":"assistant.message","agentId":"child-a","timestamp":"2026-11-01T10:00:03Z","data":{"parentToolCallId":"call-a","content":"Child turn","outputTokens":20}}`,
		}, "\n") + "\n"
		dbtest.WriteTestFile(t, path, []byte(transcript))

		archive := dbtest.OpenTestDB(t)
		firstEngine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "machine-a",
		})
		t.Cleanup(firstEngine.Close)
		require.Zero(t, firstEngine.SyncAll(t.Context(), nil).Failed)

		// Append to the transcript and run SyncSingleSession with a new machine label.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(`{"type":"assistant.message","timestamp":"2026-11-01T10:00:05Z","data":{"content":"Main follow-up","model":"gpt-5.4","outputTokens":5}}` + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		secondEngine := agentsync.NewEngine(t.Context(), archive, agentsync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}},
			Machine:   "machine-b",
		})
		t.Cleanup(secondEngine.Close)
		require.NoError(t, secondEngine.SyncSingleSession(parentID))

		parent, err := archive.GetSessionFull(t.Context(), parentID)
		require.NoError(t, err)
		require.NotNil(t, parent)
		assert.Equal(t, "machine-a", parent.Machine, "single-session refresh must preserve archived parent machine label")

		child, err := archive.GetSessionFull(t.Context(), childID)
		require.NoError(t, err)
		require.NotNil(t, child)
		assert.Equal(t, "machine-a", child.Machine, "single-session refresh must preserve archived child machine label")
	})
}
