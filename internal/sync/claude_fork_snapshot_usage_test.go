package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// A marked fork that copied two nonconsecutive snapshots of one Claude
// response must report only its own output tokens through GetSessionUsage.
func TestClaudeMarkedForkCopiedSnapshotsLeaveUsageOutput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const id = "fork-snapshot-usage"
	root := t.TempDir()
	path := filepath.Join(root, "project", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	copied := func(line string) string {
		return strings.Replace(line, `"sessionId":"`+id+`"`,
			`"sessionId":"`+id+`","forkedFrom":{"sessionId":"parent"}`, 1)
	}
	assistant := func(uuid, parent, ts, msg, req string, input, output int) string {
		return fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":%q,"sessionId":%q,"requestId":%q,"message":{"id":%q,"model":"claude-sonnet-4-20250514","content":[{"type":"text","text":"reply"}],"usage":{"input_tokens":%d,"output_tokens":%d}}}`,
			uuid, parent, ts, id, req, msg, input, output)
	}
	user := func(uuid, parent, ts, text string) string {
		return fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%q,"timestamp":%q,"sessionId":%q,"message":{"content":%q}}`,
			uuid, parent, ts, id, text)
	}
	content := strings.Join([]string{
		copied(user("c1", "", "2026-08-30T10:00:00Z", "copied prompt")),
		copied(assistant("c2", "c1", "2026-08-30T10:00:01Z", "msg-shared", "req-shared", 500, 5)),
		copied(user("c3", "c2", "2026-08-30T10:00:02Z", "copied follow-up")),
		copied(assistant("c4", "c3", "2026-08-30T10:00:03Z", "msg-shared", "req-shared", 500, 631)),
		user("o1", "c4", "2100-01-02T10:00:00Z", "own prompt"),
		assistant("o2", "o1", "2100-01-02T10:00:01Z", "msg-own", "req-own", 10, 7),
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

	msgs, err := database.GetAllMessages(ctx, id)
	require.NoError(t, err)
	var replay int
	for _, m := range msgs {
		if m.SourceType == parser.SourceForkReplay || m.SourceSubtype == parser.SourceForkReplay {
			replay++
		}
	}
	require.Equal(t, 4, replay, "copied rows and their replay labels stay stored")

	usage, err := database.GetSessionUsage(ctx, id, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.TotalOutputTokens)
	assert.Equal(t, 10, usage.PeakContextTokens)
}
