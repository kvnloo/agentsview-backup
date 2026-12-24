//go:build pgtest

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawderive"
)

// claudeSplitOutcome carries a Claude session whose stored total counts one
// split response twice (460 + 465) the way captures before the split-response
// fix did.
func claudeSplitOutcome() rawderive.ParsedManifest {
	return rawderive.ParsedManifest{Outcome: parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace:      true,
		Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:                   "claude:split",
				SourceSessionID:      "split",
				Agent:                parser.AgentClaude,
				Project:              "synthetic",
				Machine:              "capture-device",
				StartedAt:            time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				TotalOutputTokens:    925,
				HasTotalOutputTokens: true,
				// History preservation applies only to Claude .jsonl transcripts.
				File: parser.FileInfo{
					Path: "/home/user/.claude/projects/synthetic/split.jsonl",
					Size: 4096,
				},
			},
			Messages: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "hi"},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "part of it",
					ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
					OutputTokens: 460, HasOutputTokens: true},
				{Ordinal: 2, Role: parser.RoleAssistant, Content: "all of it",
					ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
					OutputTokens: 465, HasOutputTokens: true},
			},
		}}},
	}}
}

// A retained Claude payload keeps its old doubled total until the stored
// version advances past ClaudeSplitResponseDataVersion; materializing it or
// refreshing its metadata first recomputes the total from its messages.
func TestRawProjectionNormalizesRetainedClaudeOutputTotal(t *testing.T) {
	f := newProjectionFixture(t)
	outcome := claudeSplitOutcome()
	m, receipt := f.accept(t, "device-a", "initial", "", parser.AgentClaude)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))
	before, err := f.sink.Resolve(t.Context(), "claude:split")
	require.NoError(t, err)

	readTotal := func(sessionID string) (total int64, version int) {
		t.Helper()
		require.NoError(t, f.runtime.QueryRowContext(t.Context(),
			`SELECT total_output_tokens, data_version FROM sessions WHERE id=$1`,
			sessionID,
		).Scan(&total, &version))
		return total, version
	}

	total, version := readTotal(before.SessionID)
	assert.Equal(t, int64(465), total)
	assert.Equal(t, db.CurrentMirrorDataVersion(), version)

	// Simulate a row stored before the split-response version with the old
	// doubled total, then let a shortened capture preserve the older payload.
	_, err = f.runtime.ExecContext(t.Context(),
		`UPDATE sessions SET total_output_tokens=925, data_version=234, pr_links='' WHERE id=$1`,
		before.SessionID,
	)
	require.NoError(t, err)
	// A truncated Claude archive parse keeps the stored payload.
	outcome.Outcome.Results[0].Result.Messages = nil
	outcome.Outcome.Results[0].Result.Session.IsTruncated = true
	m, _ = f.accept(t, "device-a", "replay", receipt.Receipt, parser.AgentClaude)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))

	after, err := f.sink.Resolve(t.Context(), "claude:split")
	require.NoError(t, err)
	assert.Equal(t, before.SessionID, after.SessionID)
	total, version = readTotal(after.SessionID)
	assert.Equal(t, int64(465), total)
	assert.Equal(t, db.CurrentMirrorDataVersion(), version)
}
