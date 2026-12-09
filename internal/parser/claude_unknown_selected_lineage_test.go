package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeUnknownSelectedLineageVersionStillFindsSiblingParent(t *testing.T) {
	t.Parallel()
	fork := `{"type":"derived-from","v":2,"sessions":[]}` + "\n" + lineageForkContent()
	_, path := writeLineageFixture(t, "orig-1111.jsonl", lineageOriginalContent(), "fork-2222.jsonl", fork)
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	assert.Len(t, results[0].Messages, 2)
}
