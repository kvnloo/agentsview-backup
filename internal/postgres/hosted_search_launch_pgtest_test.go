//go:build pgtest

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestHostedSearchScopesLaunchedChild(t *testing.T) {
	f, writer, gen, generation, encode := hostedVectorTestSetup(t, false)
	outcome := projectionOutcome("needle parent")
	child := projectionOutcome("needle child").Outcome.Results[0]
	child.Result.Session.ID = "codex:child"
	child.Result.Session.SourceSessionID = "child"
	outcome.Outcome.Results[0].Result.Messages[1].ToolCalls[0].SubagentSessionID = "codex:child"
	outcome.Outcome.Results = append(outcome.Outcome.Results, child)
	manifest, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, manifest), manifest, outcome))
	require.NoError(t, EmbedBatch(t.Context(), writer, gen, encode, 128, 1, false))
	parent, err := f.sink.Resolve(t.Context(), "codex:portable")
	require.NoError(t, err)
	childID, err := f.sink.Resolve(t.Context(), "codex:child")
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `UPDATE vector_documents SET subordinate=(session_id=$1) WHERE session_id=ANY($2)`, parent.SessionID, []string{parent.SessionID, childID.SessionID})
	require.NoError(t, err)
	h, err := newHostedAdapter(t.Context(), writer, f.tenant)
	require.NoError(t, err)
	h.SetVectorSearcher(NewVectorSearcher(writer, generation, 2, 128, func(context.Context, string) ([]float32, error) { return []float32{1, 0}, nil }))
	for _, mode := range []string{"substring", "regex", "terms", "semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct{ scope, id string }{{"top", "codex:portable"}, {"subordinate", "codex:child"}} {
				page, err := h.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "needle", Mode: mode, Scope: tc.scope, IncludeOneShot: true, IncludeAutomated: true, Limit: 1})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				assert.Equal(t, tc.id, page.Matches[0].SessionID)
				assert.Equal(t, tc.scope == "subordinate", page.Matches[0].Subordinate)
				if tc.scope == "subordinate" {
					assert.Equal(t, "codex:portable", page.Matches[0].ParentSessionID)
					assert.Equal(t, "subagent", page.Matches[0].Relationship)
				}
			}
		})
	}
}
