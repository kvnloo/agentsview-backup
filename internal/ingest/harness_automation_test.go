package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestDeliveredReviewerPromptStaysInteractiveThroughSync(t *testing.T) {
	prompt := "You are a code reviewer. Review the code."
	d := dbtest.OpenTestDB(t)
	msgs := []db.Message{
		{SessionID: "s", Ordinal: 0, Role: "user", Content: prompt},
		{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "ok"},
		{SessionID: "s", Ordinal: 2, Role: "user", Content: "delivery", SourceSubtype: parser.SourceSubtypeHarnessMessage},
	}
	session := db.Session{ID: "s", Project: "proj", Machine: "m", Agent: "claude", FirstMessage: &prompt}
	require.NoError(t, ingest.ApplySessionMessageDerivedFieldsContext(t.Context(), &session, msgs, false))
	assert.Equal(t, 1, session.UserMessageCount)
	require.NoError(t, d.UpsertSession(t.Context(), session))
	got, err := d.GetSession(t.Context(), "s")
	require.NoError(t, err)
	assert.False(t, got.IsAutomated)
}
