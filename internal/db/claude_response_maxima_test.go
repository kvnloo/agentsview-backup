package db

import (
	"encoding/json/jsontext"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func claudeSnapshotMessage(sessionID string, ordinal, output int, msgID, reqID string) Message {
	return Message{
		SessionID:       sessionID,
		Ordinal:         ordinal,
		Role:            "assistant",
		Model:           "claude-opus-4-6",
		HasOutputTokens: true,
		OutputTokens:    output,
		ClaudeMessageID: msgID,
		ClaudeRequestID: reqID,
		TokenUsage:      jsontext.Value(`{"output_tokens":` + strconv.Itoa(output) + `}`),
	}
}

// TestClaudeResponseOutputMaximaReadsRequestedResponses checks that the
// append lookup keeps the largest stored count for each requested response
// and ignores the rest of the session's history.
func TestClaudeResponseOutputMaximaReadsRequestedResponses(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "claude:maxima", "proj", func(s *Session) {
		s.Agent = "claude-code"
	})
	insertSession(t, d, "claude:other", "proj", func(s *Session) {
		s.Agent = "claude-code"
	})
	insertMessages(t, d,
		claudeSnapshotMessage("claude:maxima", 0, 460, "msg-a", "req-1"),
		claudeSnapshotMessage("claude:maxima", 1, 465, "msg-a", "req-1"),
		claudeSnapshotMessage("claude:maxima", 2, 300, "msg-a", "req-2"),
		claudeSnapshotMessage("claude:maxima", 3, 100, "msg-b", "req-1"),
		claudeSnapshotMessage("claude:other", 0, 999, "msg-a", "req-1"),
	)

	got, err := d.ClaudeResponseOutputMaxima(ctx, "claude:maxima", []ClaudeResponseUsageKey{
		{MessageID: "msg-a", RequestID: "req-1"},
		{MessageID: "msg-b", RequestID: "req-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[ClaudeResponseUsageKey]int{
		{MessageID: "msg-a", RequestID: "req-1"}: 465,
		{MessageID: "msg-b", RequestID: "req-1"}: 100,
	}, got)

	// Responses the caller did not ask for are not scanned into the map,
	// and a requested response with no stored rows stays absent.
	got, err = d.ClaudeResponseOutputMaxima(ctx, "claude:maxima", []ClaudeResponseUsageKey{
		{MessageID: "msg-c", RequestID: "req-1"},
	})
	require.NoError(t, err)
	assert.Empty(t, got)

	got, err = d.ClaudeResponseOutputMaxima(ctx, "claude:maxima", nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}
