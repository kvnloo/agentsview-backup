//go:build fts5

package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

const reviewerPrompt = "You are a code reviewer. Review the code."

func deliveryMsg(sid string, ordinal int) Message {
	m := userMsg(sid, ordinal, "delivery")
	m.SourceSubtype = parser.SourceSubtypeHarnessMessage
	return m
}

func TestIsAutomatedTranscriptIgnoresDeliveredSession(t *testing.T) {
	alone := []Message{userMsg("s", 0, reviewerPrompt)}
	delivered := append(append([]Message(nil), alone...), deliveryMsg("s", 1))
	assert.True(t, IsAutomatedTranscript(1, alone, nil), "a lone reviewer prompt is automated")
	assert.False(t, IsAutomatedTranscript(1, delivered, nil), "a delivery makes the session multi-turn")
}

func TestUpsertKeepsDeliveredReviewerPromptInteractive(t *testing.T) {
	d := testDB(t)
	for id, delivered := range map[string]bool{"alone": false, "delivered": true} {
		insertSession(t, d, id, "proj", func(s *Session) {
			fm := reviewerPrompt
			s.FirstMessage = &fm
			s.UserMessageCount = 1
			s.RecordHarnessDelivery(delivered)
		})
	}
	alone, err := d.GetSession(t.Context(), "alone")
	require.NoError(t, err)
	assert.True(t, alone.IsAutomated)
	delivered, err := d.GetSession(t.Context(), "delivered")
	require.NoError(t, err)
	assert.False(t, delivered.IsAutomated)
}

func TestBackfillAuditKeepsDeliveredReviewerPromptInteractive(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"alone", "delivered"} {
		insertSession(t, d, id, "proj", func(s *Session) {
			fm := reviewerPrompt
			s.FirstMessage = &fm
			s.MessageCount = 3
			s.UserMessageCount = 1
		})
		msgs := []Message{userMsg(id, 0, reviewerPrompt), asstMsg(id, 1, "ok")}
		if id == "delivered" {
			msgs = append(msgs, deliveryMsg(id, 2))
		}
		insertMessages(t, d, msgs...)
	}
	// Mark both automated as pre-fix data did, then audit.
	_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET is_automated = 1")
	require.NoError(t, err)
	_, err = d.getWriter().Exec(ctx, "DELETE FROM stats WHERE key = ?", ClassifierHashKey)
	require.NoError(t, err)
	d.mu.Lock()
	err = d.backfillIsAutomatedLocked(ctx, d.getWriter())
	d.mu.Unlock()
	require.NoError(t, err)

	alone, err := d.GetSession(ctx, "alone")
	require.NoError(t, err)
	assert.True(t, alone.IsAutomated)
	delivered, err := d.GetSession(ctx, "delivered")
	require.NoError(t, err)
	assert.False(t, delivered.IsAutomated)
}

func TestUsageExcludeOneShotKeepsDeliveredSession(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	tokenUsage := []byte(`{"input_tokens":100,"output_tokens":50}`)
	for _, id := range []string{"typed-only", "delivered"} {
		insertSession(t, d, id, "proj", func(s *Session) {
			s.Agent = "claude"
			s.MessageCount = 3
			s.UserMessageCount = 1
			s.StartedAt = new("2024-06-15T10:00:00Z")
		})
		msgs := []Message{{
			SessionID: id, Ordinal: 0, Role: "assistant", Timestamp: "2024-06-15T10:30:00Z",
			Model: "claude-sonnet", TokenUsage: tokenUsage,
		}}
		if id == "delivered" {
			m := deliveryMsg(id, 1)
			m.Timestamp = "2024-06-15T10:31:00Z"
			msgs = append(msgs, m)
		}
		insertMessages(t, d, msgs...)
	}
	filter := UsageFilter{From: "2024-06-01", To: "2024-06-30", ExcludeOneShot: true}
	warmJournaledUsage(t, d, filter)
	daily, err := d.GetDailyUsage(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 100, daily.Totals.InputTokens, "only the delivered session shows by default")
	top, err := d.GetTopSessionsByCost(ctx, filter, 10)
	require.NoError(t, err)
	require.Len(t, top, 1)
	assert.Equal(t, "delivered", top[0].SessionID)
}

func TestUsageMinUserMessagesCountsTypedPromptsOnly(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	tokenUsage := []byte(`{"input_tokens":100,"output_tokens":50}`)
	for _, id := range []string{"typed-only", "delivered", "two-typed"} {
		insertSession(t, d, id, "proj", func(s *Session) {
			s.Agent = "claude"
			s.MessageCount = 3
			s.UserMessageCount = 1
			if id == "two-typed" {
				s.UserMessageCount = 2
			}
			s.StartedAt = new("2024-06-15T10:00:00Z")
		})
		msgs := []Message{{
			SessionID: id, Ordinal: 0, Role: "assistant", Timestamp: "2024-06-15T10:30:00Z",
			Model: "claude-sonnet", TokenUsage: tokenUsage,
		}}
		if id == "delivered" {
			m := deliveryMsg(id, 1)
			m.Timestamp = "2024-06-15T10:31:00Z"
			msgs = append(msgs, m)
		}
		insertMessages(t, d, msgs...)
	}
	for _, tc := range []struct {
		name   string
		filter UsageFilter
		want   int
	}{
		{"one typed prompt minimum", UsageFilter{MinUserMessages: 1}, 300},
		{"two typed prompts minimum", UsageFilter{MinUserMessages: 2}, 100},
		{"two typed prompts and no one-shot", UsageFilter{MinUserMessages: 2, ExcludeOneShot: true}, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := tc.filter
			filter.From, filter.To = "2024-06-01", "2024-06-30"
			warmJournaledUsage(t, d, filter)
			daily, err := d.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, daily.Totals.InputTokens)
		})
	}
}

func TestUsageOnlyProjectionKeepsDeliveredReviewerPromptInteractive(t *testing.T) {
	fm := reviewerPrompt
	session := Session{ID: "s", Agent: "gemini", FirstMessage: &fm, UserMessageCount: 1}
	messages := []Message{userMsg("s", 0, reviewerPrompt), deliveryMsg("s", 1)}
	projected, _ := ProjectSessionForStoragePolicy(session, messages, config.ArchiveContentUsage)
	assert.False(t, projected.IsAutomated, "a delivery makes the session interactive")
	projected, _ = ProjectSessionForStoragePolicy(session, messages[:1], config.ArchiveContentUsage)
	assert.True(t, projected.IsAutomated, "a lone reviewer prompt stays automated")
}

func TestUsageOnlyKeepsDeliveryMarkerWithoutReplyBoundaries(t *testing.T) {
	session := Session{ID: "s", Agent: "gemini", UserMessageCount: 1}
	messages := []Message{userMsg("s", 0, "prompt"), deliveryMsg("s", 1)}
	_, projected := ProjectSessionForStoragePolicy(session, messages, config.ArchiveContentUsage)
	require.Len(t, projected, 1)
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, projected[0].SourceSubtype)
	assert.Empty(t, projected[0].Content)

	source := testDB(t)
	require.NoError(t, source.UpsertSession(t.Context(), Session{ID: "s", Agent: "gemini", FilePath: new("/synthetic/session.jsonl")}))
	require.NoError(t, source.InsertMessages(t.Context(), messages))
	destination := testDB(t)
	destination.SetArchiveContent(config.ArchiveContentUsage)
	copied, err := destination.CopyOrphanedDataFromExcluding(t.Context(), source.Path(), nil)
	require.NoError(t, err)
	require.Len(t, copied, 1)
	stored, err := destination.GetAllMessages(t.Context(), "s")
	require.NoError(t, err)
	require.Len(t, stored, 1)
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, stored[0].SourceSubtype)
}
