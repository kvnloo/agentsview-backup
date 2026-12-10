//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

// A fork's stored output total leaves copied snapshots out, so
// GetSessionUsage must not deduct them as duplicates.
func TestClickHouseSessionUsageCopiedSnapshotsLeaveOutput(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const id = "fork-snapshot-usage"
	local, target := seedFixture(t)
	ts := func(s int) string { return "2026-01-12T03:00:0" + string(rune('0'+s)) + ".000Z" }
	snap := func(ordinal int, usage, msgID, reqID, subtype string) db.Message {
		m := usagePriceMessage(id, ordinal, ts(ordinal), "claude-test", usage)
		m.ClaudeMessageID, m.ClaudeRequestID = msgID, reqID
		if subtype != "" {
			m.SourceSubtype = subtype
		}
		return m
	}
	sess := fixtureSession(id, "gamma", "fork", ts(0), 3)
	sess.Agent = "claude"
	sess.TotalOutputTokens, sess.HasTotalOutputTokens = 7, true
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: sess,
		Messages: []db.Message{
			snap(0, `{"input_tokens":500,"output_tokens":5}`, "m-shared", "r-shared", "fork_replay"),
			snap(1, `{"input_tokens":500,"output_tokens":631}`, "m-shared", "r-shared", "fork_replay"),
			snap(2, `{"input_tokens":10,"output_tokens":7}`, "m-own", "r-own", ""),
		},
		DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)
	syncer := newTestSync(t, local, target, storage.PusherOptions{})
	store := newTestStore(t, syncer.conn, syncer.target)
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)

	usage, err := store.GetSessionUsage(ctx, id, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.TotalOutputTokens)
}
