//go:build pgtest

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestHostedSearchScopesLaunchedChild(t *testing.T) {
	f, writer, gen, generation, encode := hostedVectorTestSetup(t, false)
	outcome := projectionOutcome("needle parent")
	child := projectionOutcome("needle child").Outcome.Results[0]
	child.Result.Session.ID = "codex:child"
	child.Result.Session.SourceSessionID = "child"
	child.Result.Session.Project = "child-project"
	child.Result.Session.Agent = parser.AgentClaude
	child.Result.Messages = child.Result.Messages[:1]
	outcome.Outcome.Results[0].Result.Messages = append(outcome.Outcome.Results[0].Result.Messages, parser.ParsedMessage{Ordinal: 2, Role: parser.RoleUser, Content: "needle parent again"})
	unrelated := projectionOutcome("needle unrelated").Outcome.Results[0]
	unrelated.Result.Session.ID = "codex:unrelated"
	unrelated.Result.Session.SourceSessionID = "unrelated"
	outcome.Outcome.Results[0].Result.Messages[1].ToolCalls[0].SubagentSessionID = "codex:child"
	outcome.Outcome.Results = append(outcome.Outcome.Results, child, unrelated)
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
	stats, err := h.GetStats(t.Context(), false, false)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.SessionCount)
	assert.Equal(t, 5, stats.MessageCount)
	assert.Equal(t, 1, stats.ProjectCount)
	projects, err := h.GetProjects(t.Context(), false, false)
	require.NoError(t, err)
	assert.Equal(t, []db.ProjectInfo{{Name: "synthetic", SessionCount: 2}}, projects)
	agents, err := h.GetAgents(t.Context(), false, false)
	require.NoError(t, err)
	assert.Equal(t, []db.AgentInfo{{Name: "codex", SessionCount: 2}}, agents)
	for _, mode := range []string{"substring", "regex", "terms", "semantic", "hybrid"} {
		t.Run(mode+"-exclude-one-shot", func(t *testing.T) {
			page, err := h.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "needle", Mode: mode, Scope: "subordinate", IncludeAutomated: true, Limit: 10})
			require.NoError(t, err)
			require.NotEmpty(t, page.Matches)
			for _, match := range page.Matches {
				assert.Equal(t, "codex:child", match.SessionID)
			}
			page, err = h.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "needle", Mode: mode, Scope: "all", IncludeAutomated: true, Limit: 10})
			require.NoError(t, err)
			ids := make(map[string]bool)
			for _, match := range page.Matches {
				ids[match.SessionID] = true
			}
			assert.Equal(t, map[string]bool{"codex:portable": true, "codex:child": true}, ids)
		})
	}
	for _, mode := range []string{"substring", "regex", "terms", "semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct{ scope, id string }{{"top", "codex:portable"}, {"subordinate", "codex:child"}} {
				page, err := h.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "needle", Mode: mode, Scope: tc.scope, SessionID: tc.id, IncludeOneShot: true, IncludeAutomated: true, Limit: 1})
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
