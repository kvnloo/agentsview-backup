//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fork's stored output total leaves copied snapshots out, so
// GetSessionUsage must not deduct them as duplicates.
func TestPGSessionUsageCopiedSnapshotsLeaveOutput(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, message_count,
			user_message_count, total_output_tokens, has_total_output_tokens
		) VALUES (
			'pg-fork-snap', 'test-machine', 'proj', 'claude',
			'2026-07-30T10:00:00Z'::timestamptz, 3, 1, 7, TRUE
		)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, claude_message_id, claude_request_id,
			source_subtype
		) VALUES
		('pg-fork-snap', 0, 'assistant', 'a', '2026-07-30T10:00:01Z'::timestamptz, 1,
		 'claude-sonnet-4-20250514', '{"input_tokens":500,"output_tokens":5}',
		 'm-shared', 'r-shared', 'fork_replay'),
		('pg-fork-snap', 1, 'assistant', 'b', '2026-07-30T10:00:02Z'::timestamptz, 1,
		 'claude-sonnet-4-20250514', '{"input_tokens":500,"output_tokens":631}',
		 'm-shared', 'r-shared', 'fork_replay'),
		('pg-fork-snap', 2, 'assistant', 'c', '2026-07-30T10:00:03Z'::timestamptz, 1,
		 'claude-sonnet-4-20250514', '{"input_tokens":10,"output_tokens":7}',
		 'm-own', 'r-own', '')`)
	require.NoError(t, err)
	_, err = backfillMessageUsageCountersPG(ctx, store.DB())
	require.NoError(t, err)

	usage, err := store.GetSessionUsage(ctx, "pg-fork-snap", false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 7, usage.TotalOutputTokens)
}
