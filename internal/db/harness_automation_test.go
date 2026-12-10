//go:build fts5

package db

import (
	"fmt"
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

func TestDeliveredReviewerPromptStaysInteractive(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	prompt := userMsg("", 0, reviewerPrompt)
	for _, id := range []string{"alone", "delivered", "roborev"} {
		prompt.SessionID = id
		msgs := []Message{prompt}
		if id != "alone" {
			msgs = append(msgs, deliveryMsg(id, 1))
		}
		insertSession(t, d, id, "proj", func(s *Session) {
			s.FirstMessage = new(reviewerPrompt)
			s.MessageCount = len(msgs)
			s.UserMessageCount = 1
			if id == "roborev" {
				s.SessionKind = parser.SessionKindRoborev
			}
			s.RecordHarnessDelivery(msgs)
		})
		insertMessages(t, d, msgs...)
	}
	assertAutomated := func(stage string) {
		t.Helper()
		for id, want := range map[string]bool{"alone": true, "delivered": false, "roborev": true} {
			got, err := d.GetSession(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, want, got.IsAutomated, "%s: %s", stage, id)
		}
	}
	assertAutomated("write")

	// The full audit runs when no classifier hash is stored, and the bounded
	// audit when the hash matches. Both must repair a wrong verdict.
	for _, full := range []bool{true, false} {
		_, err := d.getWriter().Exec(ctx, "UPDATE sessions SET is_automated = (id = 'delivered'), automation_audit = 1")
		require.NoError(t, err)
		if full {
			_, err = d.getWriter().Exec(ctx, "DELETE FROM stats WHERE key = ?", ClassifierHashKey)
			require.NoError(t, err)
		}
		d.mu.Lock()
		err = d.backfillIsAutomatedLocked(ctx, d.getWriter())
		d.mu.Unlock()
		require.NoError(t, err)
		assertAutomated(fmt.Sprintf("audit full=%t", full))
	}
}

func TestLateDeliveryMakesReviewerSessionInteractive(t *testing.T) {
	for _, content := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(content), func(t *testing.T) {
			d := testDB(t)
			d.SetArchiveContent(content)
			insertSession(t, d, "s", "proj", func(s *Session) {
				s.Agent = "claude"
				s.FirstMessage = new(reviewerPrompt)
				s.MessageCount = 1
				s.UserMessageCount = 1
			})
			insertMessages(t, d, userMsg("s", 0, reviewerPrompt))
			before, err := d.GetSession(t.Context(), "s")
			require.NoError(t, err)
			require.True(t, before.IsAutomated)

			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s", []Message{
				userMsg("s", 0, reviewerPrompt), deliveryMsg("s", 1),
			}))
			after, err := d.GetSession(t.Context(), "s")
			require.NoError(t, err)
			assert.False(t, after.IsAutomated)
		})
	}
}

func TestUsageOnlyProjectionKeepsDeliveredReviewerPromptInteractive(t *testing.T) {
	session := Session{ID: "s", Agent: "gemini", FirstMessage: new(reviewerPrompt), UserMessageCount: 1}
	messages := []Message{userMsg("s", 0, reviewerPrompt), deliveryMsg("s", 1)}
	projected, _ := ProjectSessionForStoragePolicy(session, messages, config.ArchiveContentUsage)
	assert.False(t, projected.IsAutomated)
	projected, _ = ProjectSessionForStoragePolicy(session, messages[:1], config.ArchiveContentUsage)
	assert.True(t, projected.IsAutomated, "a lone reviewer prompt stays automated")
}

func TestUsageMinUserMessagesCountsTypedPromptsOnly(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"typed-only", "delivered", "two-typed", "delivered-only"} {
		tokenUsage := []byte(`{"input_tokens":100,"output_tokens":50}`)
		typedCount := 1
		if id == "two-typed" {
			typedCount = 2
		}
		if id == "delivered-only" {
			typedCount = 0
			tokenUsage = []byte(`{"input_tokens":50,"output_tokens":25}`)
		}
		msgs := make([]Message, 0, 3)
		for range typedCount {
			msg := userMsg(id, len(msgs), "typed prompt")
			msg.Timestamp = "2024-06-15T10:00:00Z"
			msgs = append(msgs, msg)
		}
		if id == "delivered" || id == "delivered-only" {
			m := deliveryMsg(id, len(msgs))
			m.Timestamp = "2024-06-15T10:31:00Z"
			msgs = append(msgs, m)
		}
		msgs = append(msgs, Message{
			SessionID: id, Ordinal: len(msgs), Role: "assistant", Timestamp: "2024-06-15T10:30:00Z",
			Model: "claude-sonnet", TokenUsage: tokenUsage,
		})
		insertSession(t, d, id, "proj", func(s *Session) {
			s.Agent = "claude"
			s.MessageCount = len(msgs)
			s.UserMessageCount = typedCount
			s.StartedAt = new("2024-06-15T10:00:00Z")
		})
		insertMessages(t, d, msgs...)
	}
	for _, tc := range []struct {
		name   string
		filter UsageFilter
		want   int
	}{
		{"one typed prompt minimum", UsageFilter{MinUserMessages: 1}, 300},
		{"two typed prompts minimum", UsageFilter{MinUserMessages: 2}, 100},
		{"exclude one-shot", UsageFilter{ExcludeOneShot: true}, 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter := tc.filter
			filter.From, filter.To = "2024-06-01", "2024-06-30"
			warmJournaledUsage(t, d, filter)
			daily, err := d.GetDailyUsage(ctx, filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, daily.Totals.InputTokens)
			if tc.name == "exclude one-shot" {
				top, err := d.GetTopSessionsByCost(ctx, filter, 10)
				require.NoError(t, err)
				var ids []string
				for _, session := range top {
					ids = append(ids, session.SessionID)
				}
				assert.ElementsMatch(t, []string{"delivered", "delivered-only", "two-typed"}, ids)
			}
		})
	}
}

func TestOneShotFilterKeepsDeliveredOnlySession(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "delivered-only", "proj", func(s *Session) {
		s.MessageCount = 1
		s.UserMessageCount = 0
	})
	insertMessages(t, d, deliveryMsg("delivered-only", 0))

	page, err := d.ListSessions(ctx, SessionFilter{Project: "proj", ExcludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "delivered-only", page.Sessions[0].ID)

	search, err := d.SearchContent(ctx, ContentSearchFilter{
		Pattern: "delivery", Mode: "substring", Sources: []string{"messages"}, Limit: 10,
	})
	require.NoError(t, err)
	require.NotEmpty(t, search.Matches)
	assert.Equal(t, "delivered-only", search.Matches[0].SessionID)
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

	claudeSession := Session{ID: "claude-s", Agent: "claude", UserMessageCount: 1}
	claudeMessages := []Message{userMsg("claude-s", 0, "prompt"), deliveryMsg("claude-s", 1)}
	_, projected = ProjectSessionForStoragePolicy(claudeSession, claudeMessages, config.ArchiveContentUsage)
	require.Len(t, projected, 2)
	assert.Equal(t, usageReplyBoundarySource, projected[0].SourceType)
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, projected[1].SourceSubtype)
	assert.Empty(t, projected[1].SourceType)

	claudeSource := testDB(t)
	require.NoError(t, claudeSource.UpsertSession(t.Context(), Session{ID: "claude-s", Agent: "claude", FilePath: new("/synthetic/claude.jsonl")}))
	require.NoError(t, claudeSource.InsertMessages(t.Context(), claudeMessages))
	claudeDestination := testDB(t)
	claudeDestination.SetArchiveContent(config.ArchiveContentUsage)
	claudeCopied, err := claudeDestination.CopyOrphanedDataFromExcluding(t.Context(), claudeSource.Path(), nil)
	require.NoError(t, err)
	require.Len(t, claudeCopied, 1)
	claudeStored, err := claudeDestination.GetAllMessages(t.Context(), "claude-s")
	require.NoError(t, err)
	require.Len(t, claudeStored, 2)
	assert.Equal(t, usageReplyBoundarySource, claudeStored[0].SourceType)
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, claudeStored[1].SourceSubtype)
	assert.Empty(t, claudeStored[1].SourceType)
}
