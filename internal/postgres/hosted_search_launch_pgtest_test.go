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

func TestHostedMutualLaunchCallsKeepRoot(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	outcome := projectionOutcome("first")
	first := &outcome.Outcome.Results[0]
	first.Result.Messages[1].ToolCalls[0].SubagentSessionID = "codex:second"
	second := projectionOutcome("second").Outcome.Results[0]
	second.Result.Session.ID = "codex:second"
	second.Result.Session.SourceSessionID = "second"
	second.Result.Messages[1].ToolCalls[0].SubagentSessionID = "codex:portable"
	outcome.Outcome.Results = append(outcome.Outcome.Results, second)
	manifest, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, manifest), manifest, outcome))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	stats, err := h.GetStats(t.Context(), false, false)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionCount)
}

func TestHostedSelectedSearchIgnoresUnrelatedLinks(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	outcome := projectionOutcome("needle parent")
	child := projectionOutcome("needle child").Outcome.Results[0]
	child.Result.Session.ID = "codex:child"
	child.Result.Session.SourceSessionID = "child"
	outcome.Outcome.Results[0].Result.Messages[1].ToolCalls[0].SubagentSessionID = "codex:child"
	outcome.Outcome.Results = append(outcome.Outcome.Results, child)
	manifest, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, manifest), manifest, outcome))
	identity, err := f.sink.Resolve(t.Context(), "codex:child")
	require.NoError(t, err)
	seedRawUnrelatedProof(t, f, rawSourceID(manifest), identity.SessionID, 8192)
	_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO raw_session_public_aliases(alias_id,group_id) SELECT base_alias,group_id FROM raw_session_groups WHERE group_id LIKE 'filler-group-%' ON CONFLICT DO NOTHING;
 INSERT INTO raw_session_links(branch_id,kind,ordinal,call_index,event_index,target_alias) SELECT branch_id,'call',-1,-1,-1,'filler-alias-'||substr(branch_id,15) FROM raw_session_branches WHERE branch_id LIKE 'filler-branch-%' ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
	_, err = f.admin.ExecContext(t.Context(), `ANALYZE sessions; ANALYZE raw_session_links; ANALYZE raw_session_branches; ANALYZE raw_source_projections; ANALYZE raw_session_public_aliases`)
	require.NoError(t, err)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		t.Run(mode, func(t *testing.T) {
			plan := rawLookupPlan(t, f.runtime, mode, `SELECT id FROM sessions WHERE id=$1 AND `+hostedSubordinateSessionSQL("sessions"), identity.SessionID, false)
			assert.Equal(t, float64(1), plan["Actual Rows"])
			buffers := plan["Shared Hit Blocks"].(float64) + plan["Shared Read Blocks"].(float64)
			assert.Less(t, buffers, float64(500), "selected search touches unrelated relationship pages: %v", plan)
		})
	}
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	page, err := h.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "needle", Mode: "substring", Scope: "subordinate", SessionID: "codex:child", IncludeOneShot: true, IncludeAutomated: true, Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, page.Matches)
	for _, match := range page.Matches {
		assert.Equal(t, "codex:child", match.SessionID)
	}
}
