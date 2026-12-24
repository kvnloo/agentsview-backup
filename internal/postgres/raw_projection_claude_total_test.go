package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestNormalizeRetainedClaudeOutputTotalCountsEachResponseOnce(t *testing.T) {
	session := db.Session{Agent: "claude", TotalOutputTokens: 925, HasTotalOutputTokens: true}
	messages := []db.Message{
		{Ordinal: 0, Role: "user", Content: "hi"},
		// One split Claude response stored as two snapshots.
		{
			Ordinal: 1, Role: "assistant", Content: "part", HasOutputTokens: true,
			OutputTokens: 460, ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		{
			Ordinal: 2, Role: "assistant", Content: "all", HasOutputTokens: true,
			OutputTokens: 465, ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		// Output-only rows without usage details or a Claude response key
		// still contribute to the total.
		{
			Ordinal: 3, Role: "assistant", Content: "plain", HasOutputTokens: true,
			OutputTokens: 12,
		},
		{Ordinal: 4, Role: "assistant", Content: "no output"},
	}
	assert.True(t, normalizeRetainedClaudeOutputTotal(&session, messages))
	assert.Equal(t, 477, session.TotalOutputTokens)
	assert.True(t, session.HasTotalOutputTokens)

	other := db.Session{Agent: "codex", TotalOutputTokens: 100, HasTotalOutputTokens: true}
	assert.False(t, normalizeRetainedClaudeOutputTotal(&other, messages))
	assert.Equal(t, 100, other.TotalOutputTokens)
}
