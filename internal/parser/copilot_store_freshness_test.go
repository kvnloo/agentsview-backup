package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopilotStoreFingerprintWorkScalesWithChangedUsage(t *testing.T) {
	for _, count := range []int{8, 800} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			root := t.TempDir()
			store := createCopilotUsageStore(t, root)
			tx, err := store.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			for i := range count {
				id := fmt.Sprintf("session-%04d", i)
				_, err := tx.ExecContext(t.Context(), `INSERT INTO sessions VALUES (?);
     INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
     VALUES (?, 'gpt-5.4', 100, 3, '2026-09-04T17:00:02Z')`, id, id)
				require.NoError(t, err)
				path := filepath.Join(root, copilotStateDir, id, "events.jsonl")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				text := fmt.Sprintf("{\"type\":\"session.start\",\"timestamp\":\"2026-09-04T17:00:00Z\",\"data\":{\"sessionId\":%q}}\n", id) +
					fmt.Sprintf("{\"type\":\"assistant.message\",\"timestamp\":\"2026-09-04T17:00:01Z\",\"data\":{\"content\":%q,\"outputTokens\":3}}\n", strings.Repeat("x", 8192))
				require.NoError(t, os.WriteFile(path, []byte(text), 0o644))
			}
			require.NoError(t, tx.Commit())
			provider := newCopilotTestProvider(t, root)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			before := make(map[string]SourceFingerprint)
			for _, source := range sources {
				fp, err := provider.Fingerprint(t.Context(), source)
				require.NoError(t, err)
				before[source.Key] = fp
			}
			// A fresh provider restores transcript metadata from the archive's
			// fingerprint but independently rebuilds usage hashes from the store.
			cold := newCopilotTestProvider(t, root)
			for _, source := range sources {
				fp, err := cold.FingerprintWithStored(t.Context(), source, func(path string) (string, bool) {
					stored, ok := before[path]
					return stored.Hash, ok
				})
				require.NoError(t, err)
				assert.Equal(t, before[source.Key], fp)
			}
			assert.Zero(t, cold.sources.cache.transcriptBytes)
			provider = cold
			cache := provider.sources.cache
			bytesBefore, rowsBefore := cache.transcriptBytes, cache.usageRows
			_, err = store.ExecContext(t.Context(), `INSERT INTO assistant_usage_events(session_id,model,input_tokens,output_tokens,created_at)
    VALUES ('session-0000','gpt-5.4',100,7,'2026-09-04T17:00:03Z')`)
			require.NoError(t, err)
			changed, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{Path: filepath.Join(root, "session-store.db-wal"), EventKind: "write"})
			require.NoError(t, err)
			var changedKeys []string
			for _, source := range changed {
				fp, err := provider.Fingerprint(t.Context(), source)
				require.NoError(t, err)
				if fp.Hash != before[source.Key].Hash {
					changedKeys = append(changedKeys, source.Key)
				}
				assert.Equal(t, before[source.Key].MTimeNS, fp.MTimeNS)
			}
			assert.Equal(t, []string{filepath.Join(root, copilotStateDir, "session-0000", "events.jsonl")}, changedKeys)
			assert.Zero(t, cache.transcriptBytes-bytesBefore, "a store-only event must not reread transcript payloads")
			assert.Equal(t, int64(2), cache.usageRows-rowsBefore, "only the changed session's two usage rows are read")
		})
	}
}

func TestCopilotFingerprintOwnershipSizeBounds(t *testing.T) {
	t.Run("transcript with agentId omits spawn map and keeps fixed marker", func(t *testing.T) {
		root := t.TempDir()
		store := createCopilotUsageStore(t, root)
		_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;`)
		require.NoError(t, err)
		tx, err := store.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('fleet')`)
		require.NoError(t, err)
		var lines strings.Builder
		lines.WriteString(`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"fleet"}}` + "\n")
		for i := range 100 {
			callID := fmt.Sprintf("call-%03d", i)
			agentID := fmt.Sprintf("agent-%03d", i)
			fmt.Fprintf(&lines, `{"type":"assistant.message","agentId":%q,"timestamp":"2026-11-01T10:00:01Z","data":{"parentToolCallId":%q,"content":"ok","outputTokens":1}}`+"\n", agentID, callID)
			_, err = tx.ExecContext(t.Context(),
				`INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at) VALUES ('fleet', ?, ?, 'gpt-5.4', 10, 1, '2026-11-01T10:00:01Z')`,
				agentID, callID,
			)
			require.NoError(t, err)
		}
		require.NoError(t, tx.Commit())

		path := filepath.Join(root, copilotStateDir, "fleet", "events.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(lines.String()), 0o644))

		provider := newCopilotTestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)

		fp, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		ownership := restoreCopilotPersistedOwnership(fp.Hash)
		assert.True(t, ownership.HasStoreChild)
		assert.Empty(t, ownership.Spawns, "real transcripts with agentId must not embed spawn pairs in file_hash")
	})

	t.Run("mixed resolved and unresolved spawns persist only all unresolved links", func(t *testing.T) {
		root := t.TempDir()
		store := createCopilotUsageStore(t, root)
		_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;`)
		require.NoError(t, err)
		tx, err := store.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('mixed-scale')`)
		require.NoError(t, err)
		var lines strings.Builder
		lines.WriteString(`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"mixed-scale"}}` + "\n")
		for i := range 100 {
			callID := fmt.Sprintf("resolved-%03d", i)
			agentID := fmt.Sprintf("agent-r-%03d", i)
			fmt.Fprintf(&lines, `{"type":"assistant.message","agentId":%q,"timestamp":"2026-11-01T10:00:01Z","data":{"parentToolCallId":%q,"content":"ok","outputTokens":1}}`+"\n", agentID, callID)
			_, err = tx.ExecContext(t.Context(),
				`INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at) VALUES ('mixed-scale', ?, ?, 'gpt-5.4', 10, 1, '2026-11-01T10:00:01Z')`,
				agentID, callID,
			)
			require.NoError(t, err)
		}
		for i := range 70 {
			callID := fmt.Sprintf("unresolved-%03d", i)
			agentID := fmt.Sprintf("agent-u-%03d", i)
			fmt.Fprintf(&lines, `{"type":"assistant.message","timestamp":"2026-11-01T10:00:02Z","data":{"parentToolCallId":%q,"content":"ok","outputTokens":1}}`+"\n", callID)
			_, err = tx.ExecContext(t.Context(),
				`INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at) VALUES ('mixed-scale', ?, ?, 'gpt-5.4', 10, 1, '2026-11-01T10:00:02Z')`,
				agentID, callID,
			)
			require.NoError(t, err)
		}
		require.NoError(t, tx.Commit())

		path := filepath.Join(root, copilotStateDir, "mixed-scale", "events.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(lines.String()), 0o644))

		provider := newCopilotTestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)

		fp, err := provider.Fingerprint(t.Context(), sources[0])
		require.NoError(t, err)
		ownership := restoreCopilotPersistedOwnership(fp.Hash)
		assert.True(t, ownership.HasStoreChild)
		assert.Len(t, ownership.Spawns, 70, "all unresolved store-only spawns must be kept without consuming slots for transcript-resolved links")
		assert.Equal(t, "agent-u-069", ownership.Spawns["unresolved-069"])
		assert.Empty(t, ownership.Spawns["resolved-000"])
	})

	t.Run("pre-210 v4 transcript fingerprint rescans before discarding ownership", func(t *testing.T) {
		root := t.TempDir()
		store := createCopilotUsageStore(t, root)
		_, err := store.ExecContext(t.Context(), `ALTER TABLE assistant_usage_events ADD COLUMN agent_id TEXT;
ALTER TABLE assistant_usage_events ADD COLUMN parent_tool_call_id TEXT;`)
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(), `INSERT INTO sessions VALUES ('legacy-fp');
INSERT INTO assistant_usage_events(session_id,agent_id,parent_tool_call_id,model,input_tokens,output_tokens,created_at)
VALUES ('legacy-fp', 'child-a', 'call-a', 'gpt-5.4', 10, 5, '2026-11-01T10:00:01Z')`)
		require.NoError(t, err)

		path := filepath.Join(root, copilotStateDir, "legacy-fp", "events.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(
			`{"type":"session.start","timestamp":"2026-11-01T10:00:00Z","data":{"sessionId":"legacy-fp"}}`+"\n"+
				`{"type":"assistant.message","timestamp":"2026-11-01T10:00:01Z","data":{"parentToolCallId":"call-a","content":"ok","outputTokens":5}}`+"\n",
		), 0o644))

		// Build a pre-210 v4 fingerprint (FormatVersion == 0) using the exact
		// same composite stat tuple (events.jsonl + workspace.yaml) that the
		// cache checks, so only the FormatVersion guard forces a rescan.
		info, err := os.Stat(path)
		require.NoError(t, err)
		stat := fileStatTupleDigest(0xC3, path, copilotWorkspacePath(path))
		baseFP := copilotTranscriptFingerprint{
			Stat:      stat,
			Size:      info.Size(),
			Mtime:     info.ModTime().UnixNano(),
			Hash:      "legacy-digest",
			SessionID: "legacy-fp",
			UsesStore: true,
		}
		legacyEncoded, err := baseFP.encode()
		require.NoError(t, err)
		legacyHash := "copilot-session:v4:" + legacyEncoded + ":old-store-hash"

		currentFP := baseFP
		currentFP.FormatVersion = copilotTranscriptFingerprintVersion
		currentEncoded, err := currentFP.encode()
		require.NoError(t, err)
		currentHash := "copilot-session:v4:" + currentEncoded + ":old-store-hash"

		_, legacyRestored := restoreCopilotTranscriptFingerprint(legacyHash, stat)
		assert.False(t, legacyRestored, "pre-210 v4 fingerprint (FormatVersion 0) must not restore")
		_, currentRestored := restoreCopilotTranscriptFingerprint(currentHash, stat)
		assert.True(t, currentRestored, "matching stat with current FormatVersion must restore without rescan")

		provider := newCopilotTestProvider(t, root)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)

		fp, err := provider.FingerprintWithStored(t.Context(), sources[0], func(string) (string, bool) {
			return legacyHash, true
		})
		require.NoError(t, err)
		assert.Positive(t, provider.sources.cache.transcriptBytes, "legacy v4 fingerprint must rescan transcript to populate ownership metadata")
		ownership := restoreCopilotPersistedOwnership(fp.Hash)
		assert.True(t, ownership.HasStoreChild)
		assert.Equal(t, map[string]string{"call-a": "child-a"}, ownership.Spawns)

		// Cold provider with the upgraded v5 hash skips rereading transcript bytes.
		cold := newCopilotTestProvider(t, root)
		fp2, err := cold.FingerprintWithStored(t.Context(), sources[0], func(string) (string, bool) {
			return fp.Hash, true
		})
		require.NoError(t, err)
		assert.Zero(t, cold.sources.cache.transcriptBytes)
		assert.Equal(t, fp.Hash, fp2.Hash)
	})
}
