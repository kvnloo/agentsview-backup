package ingest_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestDeliveredReviewerPromptCountsTypedPromptsOnly(t *testing.T) {
	prompt := "You are a code reviewer. Review the code."
	msgs := []db.Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Content: prompt},
		{SessionID: "s", Ordinal: 1, Role: "user", Content: "delivery", SourceSubtype: parser.SourceSubtypeHarnessMessage},
	}
	session := db.Session{ID: "s", Project: "proj", Machine: "m", Agent: "claude", FirstMessage: &prompt}
	require.NoError(t, ingest.ApplySessionMessageDerivedFieldsContext(t.Context(), &session, msgs, false))
	assert.Equal(t, 1, session.UserMessageCount)
	assert.False(t, session.IsAutomated, "a delivery keeps the reviewer-prompt session interactive")

	// The stored verdict is recomputed at upsert from the delivery
	// RecordHarnessDelivery noted on the session.
	archive, err := db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, archive.Close()) })
	require.NoError(t, archive.UpsertSession(t.Context(), session))
	stored, err := archive.GetSession(t.Context(), "s")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.False(t, stored.IsAutomated, "the stored session stays interactive")
}
