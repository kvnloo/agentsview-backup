package db

import (
	"encoding/json/jsontext"
	"fmt"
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

// TestClaudeResponseOutputMaximaBatchesResponsesOverVarLimit lowers the
// reader's SQLite bind-variable limit just above one response batch and asks
// for more distinct responses than a single IN (...) can bind, crossing the
// batch boundary. Every response keeps the largest count across its stored rows.
func TestClaudeResponseOutputMaximaBatchesResponsesOverVarLimit(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	const varLimit = maxSQLVars + 16
	forceReaderVarLimit(t, d, varLimit)
	insertSession(t, d, "claude:batch", "proj", func(s *Session) {
		s.Agent = "claude-code"
	})
	total := varLimit + 4
	keys := make([]ClaudeResponseUsageKey, 0, total)
	messages := make([]Message, 0, 2*total)
	for i := range total {
		msgID := fmt.Sprintf("msg-%04d", i)
		keys = append(keys, ClaudeResponseUsageKey{MessageID: msgID, RequestID: "req-1"})
		messages = append(messages,
			claudeSnapshotMessage("claude:batch", 2*i, i+1, msgID, "req-1"),
			claudeSnapshotMessage("claude:batch", 2*i+1, i+100, msgID, "req-1"),
		)
	}
	insertMessages(t, d, messages...)

	got, err := d.ClaudeResponseOutputMaxima(ctx, "claude:batch", keys)
	require.NoError(t, err)
	require.Len(t, got, total)
	for i, key := range keys {
		assert.Equal(t, i+100, got[key], "response %d", i)
	}
	assert.Equal(t, claudeResponseOutputMaximaChunk+100, got[keys[claudeResponseOutputMaximaChunk]])
}
