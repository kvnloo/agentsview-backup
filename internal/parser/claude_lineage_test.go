package parser

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fixture lines mirror the verified on-disk shape of a Claude Code
// background handoff (issue #1370): the fork transcript replays the
// original's chain entries byte-identically except for a rewritten
// sessionId and an injected sessionKind:"bg", then appends its own
// turns. The original interactive transcript carries no sessionKind.

func lineageUserLine(uuid, parentUUID, ts, sessionID, kind, content string) string {
	parent := "null"
	if parentUUID != "" {
		parent = fmt.Sprintf("%q", parentUUID)
	}
	kindField := ""
	if kind != "" {
		kindField = fmt.Sprintf(`"sessionKind":%q,`, kind)
	}
	return fmt.Sprintf(
		`{"type":"user","uuid":%q,"parentUuid":%s,"timestamp":%q,"sessionId":%q,%s"message":{"content":%q}}`,
		uuid, parent, ts, sessionID, kindField, content,
	)
}

func lineageAssistantLine(uuid, parentUUID, ts, sessionID, kind, msgID, text string, outputTokens int) string {
	kindField := ""
	if kind != "" {
		kindField = fmt.Sprintf(`"sessionKind":%q,`, kind)
	}
	return fmt.Sprintf(
		`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":%q,"sessionId":%q,%s"message":{"id":%q,"content":[{"type":"text","text":%q}],"usage":{"input_tokens":10,"output_tokens":%d}}}`,
		uuid, parentUUID, ts, sessionID, kindField, msgID, text, outputTokens,
	)
}

// lineageQueuedCommandLine mirrors the real queued_command attachment
// shape: these records carry no uuid. Verified against controlled
// fork-resume reproductions that Claude Code never replays uuid-less
// records into a fork transcript — only uuid-bearing chain entries are
// re-persisted — so a queued_command in a fork file is always the
// fork's own.
func lineageQueuedCommandLine(ts, sessionID, prompt string) string {
	return fmt.Sprintf(
		`{"type":"attachment","timestamp":%q,"sessionId":%q,"attachment":{"type":"queued_command","commandMode":"prompt","prompt":%q}}`,
		ts, sessionID, prompt,
	)
}

// writeLineageFixture writes original + fork transcripts into one
// directory and returns their paths.
func writeLineageFixture(t *testing.T, origName, origContent, forkName, forkContent string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	origPath := filepath.Join(dir, origName)
	forkPath := filepath.Join(dir, forkName)
	require.NoError(t, os.WriteFile(origPath, []byte(origContent), 0o644))
	require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o644))
	return origPath, forkPath
}

func lineageOriginalContent() string {
	return strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
}

func lineageForkContent() string {
	return strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_02", "continued answer", 7),
	}, "\n") + "\n"
}

func TestClaudeBackgroundForkTrimsReplayAndLinksParent(t *testing.T) {
	t.Parallel()
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)

	sess := results[0].Session
	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "continued question", msgs[0].Content)
	assert.Equal(t, RoleUser, msgs[0].Role)
	assert.Equal(t, "continued answer", msgs[1].Content)
	assert.Equal(t, RoleAssistant, msgs[1].Role)

	assert.Equal(t, "orig-1111", sess.ParentSessionID)
	assert.Equal(t, RelContinuation, sess.RelationshipType)
	assert.Equal(t, "fork-2222", sess.ID)
	assert.Equal(t, "continued question", sess.FirstMessage)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)

	// Session bounds and usage come only from retained records.
	wantStart := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	wantEnd := time.Date(2026, 1, 1, 11, 0, 5, 0, time.UTC)
	assert.True(t, sess.StartedAt.Equal(wantStart), "StartedAt = %v", sess.StartedAt)
	assert.True(t, sess.EndedAt.Equal(wantEnd), "EndedAt = %v", sess.EndedAt)
	assert.Equal(t, 7, sess.TotalOutputTokens)
}

func TestClaudeBackgroundForkPrefersInteractiveOriginalOverTiedBackgroundSibling(t *testing.T) {
	t.Parallel()
	origPath, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)
	sibling := strings.ReplaceAll(lineageForkContent(), "fork-2222", "sibling-3333")
	sibling = strings.ReplaceAll(sibling, `"u2"`, `"u3"`)
	sibling = strings.ReplaceAll(sibling, `"a2"`, `"a3"`)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(origPath), "sibling-3333.jsonl"), []byte(sibling), 0o600))

	results, _, err := claudeParseFile(t.Context(), forkPath, "demo", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", results[0].Messages[0].Content)
}

func TestClaudeOriginalUnaffectedBySiblingFork(t *testing.T) {
	t.Parallel()
	origPath, _ := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, excluded, err := claudeParseFile(t.Context(),
		origPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)

	sess := results[0].Session
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "first question", results[0].Messages[0].Content)
	assert.Empty(t, sess.ParentSessionID)
	assert.Equal(t, RelNone, sess.RelationshipType)
	assert.Equal(t, 2, sess.MessageCount)
}

func TestClaudeBackgroundForkPureReplayExcluded(t *testing.T) {
	t.Parallel()
	// The fork is a byte-level replay with no post-handoff turns: it
	// duplicates the original entirely and must be excluded rather
	// than stored as a second copy of the conversation.
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	assert.Empty(t, results)
	assert.Equal(t, []string{"fork-2222"}, excluded)
}

func TestClaudeBackgroundForkChainTrimsAgainstNearestBgAncestor(t *testing.T) {
	t.Parallel()
	// Chained backgrounding: A (interactive) -> B (bg fork of A with
	// its own turns) -> C (bg fork of B with its own turns). C must
	// trim B's full replay and link to B, not partially trim against
	// A and keep B's turns duplicated. B still trims against A.
	aContent := lineageOriginalContent()
	bContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "bbbb-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "bbbb-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "bbbb-2222", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "bbbb-2222", "bg", "msg_02", "second answer", 4),
	}, "\n") + "\n"
	cContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "cccc-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "cccc-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "cccc-3333", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "cccc-3333", "bg", "msg_02", "second answer", 4),
		lineageUserLine("u5", "a2", "2026-01-01T12:00:00Z", "cccc-3333", "bg", "third question"),
		lineageAssistantLine("a5", "u5", "2026-01-01T12:00:05Z", "cccc-3333", "bg", "msg_03", "third answer", 3),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(aContent), 0o644))
	bPath := filepath.Join(dir, "bbbb-2222.jsonl")
	require.NoError(t, os.WriteFile(bPath, []byte(bContent), 0o644))
	cPath := filepath.Join(dir, "cccc-3333.jsonl")
	require.NoError(t, os.WriteFile(cPath, []byte(cContent), 0o644))

	cResults, _, err := claudeParseFile(t.Context(),
		cPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, cResults, 1)
	require.Len(t, cResults[0].Messages, 2)
	assert.Equal(t, "third question", cResults[0].Messages[0].Content)
	assert.Equal(t, "bbbb-2222", cResults[0].Session.ParentSessionID)

	bResults, _, err := claudeParseFile(t.Context(),
		bPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, bResults, 1)
	require.Len(t, bResults[0].Messages, 2)
	assert.Equal(t, "second question", bResults[0].Messages[0].Content)
	assert.Equal(t, "orig-1111", bResults[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkQueuedOnlyChainTrimsAgainstEqualBgSibling(t *testing.T) {
	t.Parallel()
	// C replays B fully and holds only a uuid-less queued prompt, so
	// its uuid content equals B's exactly. Direction between equal
	// bg twins is elected deterministically by stem — the larger stem
	// trims against the smaller — so C must link to B and keep just
	// its queued prompt, not partially trim against A and duplicate
	// B's turns.
	aContent := lineageOriginalContent()
	bContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "bbbb-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "bbbb-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "bbbb-2222", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "bbbb-2222", "bg", "msg_02", "second answer", 4),
	}, "\n") + "\n"
	cContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "cccc-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "cccc-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "cccc-3333", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "cccc-3333", "bg", "msg_02", "second answer", 4),
		lineageQueuedCommandLine("2026-01-01T12:00:00Z", "cccc-3333", "queued in c"),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(aContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bbbb-2222.jsonl"), []byte(bContent), 0o644))
	cPath := filepath.Join(dir, "cccc-3333.jsonl")
	require.NoError(t, os.WriteFile(cPath, []byte(cContent), 0o644))

	results, excluded, err := claudeParseFile(t.Context(),
		cPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "queued in c", results[0].Messages[0].Content)
	assert.Equal(t, "bbbb-2222", results[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkEqualBgTwinsElectKeeperByStem(t *testing.T) {
	t.Parallel()
	// Reverse stem order: the queued-only fork has the smaller stem,
	// so it never trims against its equal twin. The larger-stem twin
	// trims fully against the smaller and is excluded (it has no
	// content of its own), while the smaller falls back to the
	// interactive original. Every message is stored exactly once.
	aContent := lineageOriginalContent()
	smallContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "cccc-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "cccc-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "cccc-3333", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "cccc-3333", "bg", "msg_02", "second answer", 4),
		lineageQueuedCommandLine("2026-01-01T12:00:00Z", "cccc-3333", "queued in c"),
	}, "\n") + "\n"
	largeContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "dddd-4444", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "dddd-4444", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "dddd-4444", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "dddd-4444", "bg", "msg_02", "second answer", 4),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(aContent), 0o644))
	smallPath := filepath.Join(dir, "cccc-3333.jsonl")
	require.NoError(t, os.WriteFile(smallPath, []byte(smallContent), 0o644))
	largePath := filepath.Join(dir, "dddd-4444.jsonl")
	require.NoError(t, os.WriteFile(largePath, []byte(largeContent), 0o644))

	largeResults, largeExcluded, err := claudeParseFile(t.Context(),
		largePath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	assert.Empty(t, largeResults)
	assert.Equal(t, []string{"dddd-4444"}, largeExcluded)

	smallResults, smallExcluded, err := claudeParseFile(t.Context(),
		smallPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, smallResults, 1)
	assert.Empty(t, smallExcluded)
	var contents []string
	for _, m := range smallResults[0].Messages {
		contents = append(contents, m.Content)
	}
	assert.Contains(t, contents, "second question")
	assert.Contains(t, contents, "queued in c")
	assert.NotContains(t, contents, "first question")
	assert.Equal(t, "orig-1111", smallResults[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkEqualBgCopiesElectKeeperByStem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stems := []string{"aaaa-1111", "bbbb-2222", "cccc-3333"}
	for _, stem := range stems {
		content := strings.ReplaceAll(lineageForkContent(), "fork-2222", stem)
		require.NoError(t, os.WriteFile(filepath.Join(dir, stem+".jsonl"), []byte(content), 0o600))
	}
	for _, stem := range stems {
		t.Run(stem, func(t *testing.T) {
			t.Parallel()

			results, excluded, err := claudeParseFile(t.Context(),
				filepath.Join(dir, stem+".jsonl"), "demo", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			if stem != "aaaa-1111" {
				assert.Empty(t, results)
				assert.Equal(t, []string{stem}, excluded)
				return
			}
			require.Len(t, results, 1)
			assert.Empty(t, excluded)
			assert.Empty(t, results[0].Session.ParentSessionID)
			var contents []string
			for _, message := range results[0].Messages {
				contents = append(contents, message.Content)
			}
			assert.Equal(t, []string{
				"first question", "first answer", "continued question", "continued answer",
			}, contents)
		})
	}
}

func TestClaudeBackgroundForkBoundaryRetryFailsOpen(t *testing.T) {
	t.Parallel()
	// Two retained entries parented at the replay leaf (a retry right
	// after the handoff) cannot be re-rooted without collapsing the
	// retry branches into a linear merge. The trim fails open so the
	// intact DAG keeps retry semantics: only the latest branch shows.
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageAssistantLine("x1", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "msg_02", "abandoned retry", 2),
		lineageAssistantLine("x2", "a1", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_03", "final answer", 6),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	assert.Empty(t, results[0].Session.ParentSessionID)
	var contents []string
	for _, m := range results[0].Messages {
		contents = append(contents, m.Content)
	}
	assert.Contains(t, contents, "first question")
	assert.Contains(t, contents, "final answer")
	assert.NotContains(t, contents, "abandoned retry")
}

func TestClaudeBackgroundForkKeepsQueuedCommandWithoutNewChainEntry(t *testing.T) {
	t.Parallel()
	// A prompt queued at handoff lands as a fork-own uuid-less
	// queued_command before any new chain entry exists. Even though
	// every uuid-bearing line is replayed, the fork holds a real user
	// message and must be kept and linked, not excluded.
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageQueuedCommandLine("2026-01-01T11:00:00Z", "fork-2222", "queued at handoff"),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "queued at handoff", results[0].Messages[0].Content)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	assert.Equal(t, 1, results[0].Session.MessageCount)
}

func TestClaudeBackgroundForkFailOpen(t *testing.T) {
	t.Parallel()
	// Every ambiguous case must parse untrimmed and unlinked: the
	// worst allowed outcome is the status quo duplicate, never a
	// wrongly-oriented trim.
	tests := []struct {
		name        string
		origName    string
		origContent string
		forkContent string
	}{
		{
			name:        "fork not bg marked",
			origName:    "orig-1111.jsonl",
			origContent: lineageOriginalContent(),
			forkContent: strings.Join([]string{
				lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "", "first question"),
				lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "", "msg_01", "first answer", 20),
				lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "", "continued question"),
			}, "\n") + "\n",
		},
		{
			name:     "sibling has different root",
			origName: "orig-1111.jsonl",
			origContent: strings.Join([]string{
				lineageUserLine("z9", "", "2026-01-01T09:00:00Z", "orig-1111", "", "unrelated"),
			}, "\n") + "\n",
			forkContent: lineageForkContent(),
		},
		{
			// A bg transcript fully covered by a bg sibling is either
			// that sibling's ancestor or its idle copy — direction is
			// unknowable, so it must not trim.
			name:     "fork is subset of bg sibling",
			origName: "long-3333.jsonl",
			origContent: strings.Join([]string{
				lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "long-3333", "bg", "first question"),
				lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "long-3333", "bg", "msg_01", "first answer", 20),
				lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "long-3333", "bg", "continued question"),
				lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "long-3333", "bg", "msg_02", "continued answer", 7),
			}, "\n") + "\n",
			forkContent: strings.Join([]string{
				lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
				lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
				lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
			}, "\n") + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, forkPath := writeLineageFixture(t,
				tt.origName, tt.origContent,
				"fork-2222.jsonl", tt.forkContent,
			)
			results, excluded, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Empty(t, excluded)
			sess := results[0].Session
			assert.Empty(t, sess.ParentSessionID)
			assert.Equal(t, RelNone, sess.RelationshipType)
			// Untrimmed: the replayed head is retained.
			assert.Equal(t, "first question",
				firstMessageContent(results[0].Messages))
		})
	}
}

func TestClaudeBackgroundForkNoSiblingFailsOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	forkPath := filepath.Join(dir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(lineageForkContent()), 0o644))

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	assert.Empty(t, results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 4)
}

// firstNonEmpty returns the first message content, requiring at least
// one message.
func firstMessageContent(msgs []ParsedMessage) string {
	for _, m := range msgs {
		if m.Content != "" {
			return m.Content
		}
	}
	return ""
}

func TestClaudeBackgroundForkKeepsPostBoundaryCoincidentalMatch(t *testing.T) {
	t.Parallel()
	// Only the contiguous leading replay region is trimmed. An entry
	// after the boundary whose uuid also appears in the ancestor must
	// be retained.
	origContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
		lineageAssistantLine("x1", "a1", "2026-01-01T10:00:06Z", "orig-1111", "", "msg_0x", "stray original tail", 3),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u3", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "own turn"),
		lineageAssistantLine("x1", "u3", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_03", "post boundary reuse", 5),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", origContent,
		"fork-2222.jsonl", forkContent,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "own turn", msgs[0].Content)
	assert.Equal(t, "post boundary reuse", msgs[1].Content)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkPicksLongestReplayCandidate(t *testing.T) {
	t.Parallel()
	// Two interactive transcripts share the same root (a manual
	// interactive fork). The bg fork replays the longer one; its
	// parent must be the candidate whose replay run is longest.
	shortContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	longContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "long-3333", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "long-3333", "", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T10:30:00Z", "long-3333", "", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T10:30:05Z", "long-3333", "", "msg_02", "second answer", 4),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T10:30:00Z", "fork-2222", "bg", "second question"),
		lineageAssistantLine("a2", "u2", "2026-01-01T10:30:05Z", "fork-2222", "bg", "msg_02", "second answer", 4),
		lineageUserLine("u5", "a2", "2026-01-01T11:00:00Z", "fork-2222", "bg", "fork only turn"),
	}, "\n") + "\n"

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "orig-1111.jsonl"), []byte(shortContent), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "long-3333.jsonl"), []byte(longContent), 0o644))
	forkPath := filepath.Join(dir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "fork only turn", results[0].Messages[0].Content)
	assert.Equal(t, "long-3333", results[0].Session.ParentSessionID)
}

func TestClaudeBackgroundForkEqualReplayCandidatesFailOpen(t *testing.T) {
	t.Parallel()
	// Two siblings cover the same leading replay run but diverge
	// afterward. Neither can be positively identified as the fork's parent,
	// so preserve the fork intact without emitting an arbitrary relationship.
	leftContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "left-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "left-1111", "", "msg_01", "first answer", 20),
		lineageUserLine("left-u2", "a1", "2026-01-01T10:30:00Z", "left-1111", "", "left branch"),
	}, "\n") + "\n"
	rightContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "right-2222", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "right-2222", "", "msg_01", "first answer", 20),
		lineageUserLine("right-u2", "a1", "2026-01-01T10:30:00Z", "right-2222", "", "right branch"),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-3333", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-3333", "bg", "msg_01", "first answer", 20),
		lineageUserLine("fork-u2", "a1", "2026-01-01T11:00:00Z", "fork-3333", "bg", "fork question"),
	}, "\n") + "\n"

	for _, kind := range []string{"interactive", "bg"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			left, right := leftContent, rightContent
			if kind == "bg" {
				left = strings.ReplaceAll(left, `"sessionId":`, `"sessionKind":"bg","sessionId":`)
				right = strings.ReplaceAll(right, `"sessionId":`, `"sessionKind":"bg","sessionId":`)
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "left-1111.jsonl"), []byte(left), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "right-2222.jsonl"), []byte(right), 0o600))
			// A later copy of the first candidate must not clear the ambiguity.
			twin := strings.ReplaceAll(left, "left-1111", "twin-4444")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "twin-4444.jsonl"), []byte(twin), 0o600))
			forkPath := filepath.Join(dir, "fork-3333.jsonl")
			require.NoError(t, os.WriteFile(forkPath, []byte(forkContent), 0o600))

			results, excluded, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Empty(t, excluded)
			assert.Empty(t, results[0].Session.ParentSessionID)
			assert.Equal(t, RelNone, results[0].Session.RelationshipType)
			assert.Equal(t, 3, results[0].Session.MessageCount)
		})
	}
}

func TestClaudeBackgroundForkKeepsOwnUUIDLessRecords(t *testing.T) {
	t.Parallel()
	// Claude Code never replays uuid-less records into a fork
	// transcript, so every uuid-less line in a fork is the fork's own:
	// spawn-time queue-operations interleaved before the replayed
	// chain, and queued_command attachments typed into the fork later.
	// Trimming must leave all of them alone — a position-based trim
	// that discarded everything through the replay boundary would eat
	// the fork's own head records.
	origContent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageQueuedCommandLine("2026-01-01T10:00:02Z", "orig-1111", "queued in original"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	forkContent := strings.Join([]string{
		// Fork-own spawn-time records precede the replayed chain.
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-01-01T11:00:00Z","sessionId":"fork-2222","content":"{\"tool_use_id\":\"tu-1\",\"task_id\":\"task-1\"}"}`,
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:01Z", "fork-2222", "bg", "continued question"),
		lineageQueuedCommandLine("2026-01-01T11:00:02Z", "fork-2222", "queued in fork"),
		lineageAssistantLine("a2", "u2", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_02", "continued answer", 7),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", origContent,
		"fork-2222.jsonl", forkContent,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	var prompts []string
	for _, m := range results[0].Messages {
		prompts = append(prompts, m.Content)
	}
	assert.Contains(t, prompts, "queued in fork")
	assert.Contains(t, prompts, "continued question")
	assert.NotContains(t, prompts, "first question")
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	// The fork-own enqueue record written before the replayed chain
	// survives the trim: its spawn timestamp is the session start.
	wantStart := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	assert.True(t, results[0].Session.StartedAt.Equal(wantStart),
		"StartedAt = %v", results[0].Session.StartedAt)

	// The original still splices its own queued command.
	origResults, _, err := claudeParseFile(t.Context(),
		filepath.Join(filepath.Dir(forkPath), "orig-1111.jsonl"),
		"my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, origResults, 1)
	var origPrompts []string
	for _, m := range origResults[0].Messages {
		origPrompts = append(origPrompts, m.Content)
	}
	assert.Contains(t, origPrompts, "queued in original")
}

func TestClaudeUploadParseIgnoresSiblingLineage(t *testing.T) {
	t.Parallel()
	// Uploaded transcripts are parsed under a user-chosen project and
	// must never trim against whatever directory they landed in.
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, err := parseClaudeSession(forkPath, "my_app", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 4)
}

func TestClaudeProviderParseTrimsBackgroundFork(t *testing.T) {
	t.Parallel()
	// End-to-end through the local provider: project-level sources
	// resolve sibling lineage.
	root := t.TempDir()
	projDir := filepath.Join(root, "-home-user-proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "orig-1111.jsonl"),
		[]byte(lineageOriginalContent()), 0o644))
	forkPath := filepath.Join(projDir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(lineageForkContent()), 0o644))

	provider, ok := NewProvider(AgentClaude, ProviderConfig{
		Roots:   []string{root},
		Machine: "local",
	})
	require.True(t, ok)

	sources := newClaudeSourceSet([]string{root})
	source, ok := sources.sourceRef(root, forkPath)
	require.True(t, ok)

	outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "orig-1111", sess.ParentSessionID)
	assert.Equal(t, RelContinuation, sess.RelationshipType)
	assert.Len(t, outcome.Results[0].Result.Messages, 2)
}

func TestClaudeBackgroundForkIncrementalAppendContinuesFromTrim(t *testing.T) {
	t.Parallel()
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 2)

	info, err := os.Stat(forkPath)
	require.NoError(t, err)
	offset := info.Size()

	appended := lineageUserLine("u9", "a2", "2026-01-01T12:00:00Z", "fork-2222", "bg", "appended turn") + "\n"
	f, err := os.OpenFile(forkPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Stored identity mirrors what the engine persists from the full
	// parse; without it the identity-fill fallback escalates every
	// bg-marked append to a full parse.
	msgs, _, _, _, err := claudeParseSessionFrom(t.Context(), forkPath, offset, claudeIncrementalScan{
		startOrdinal:  2,
		lastEntryUUID: "a2",
		stored:        claudeStoredIdentity{sessionKind: "bg"},
	})
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, "appended turn", msgs[0].Content)
	// Ordinals continue from the trimmed message count, not the raw
	// replayed line count.
	assert.Equal(t, 2, msgs[0].Ordinal)
}

func TestClaudeLineageSniffCacheInvalidatedBySameSizeRewrite(t *testing.T) {
	t.Parallel()
	// The sniff memo keys entries by size and mtime. A same-length
	// in-place rewrite with the original mtime restored must not be
	// served from the stale entry: the re-parse has to observe the
	// new head (bg stamp and root uuid) or fork siblings are omitted
	// or misresolved. Each row proves one observable direction
	// through a full parse.
	origContent := lineageOriginalContent()
	forkContent := lineageForkContent()
	origAltRoot := strings.ReplaceAll(origContent, `"u1"`, `"z9"`)
	forkNotBG := strings.ReplaceAll(
		forkContent, `"sessionKind":"bg"`, `"sessionKind":"fg"`)

	tests := []struct {
		name       string
		warmOrig   string
		warmFork   string
		warmParent string
		rewrite    struct{ target, content string }
		wantParent string
		wantFirst  string
		wantMsgs   int
	}{
		{
			name:       "fork head rewritten without bg stamp",
			warmOrig:   origContent,
			warmFork:   forkContent,
			warmParent: "orig-1111",
			rewrite:    struct{ target, content string }{"fork", forkNotBG},
			// The fork is no longer bg-marked: no trim, no link.
			wantParent: "",
			wantFirst:  "first question",
			wantMsgs:   4,
		},
		{
			name:       "sibling head rewritten to the fork root",
			warmOrig:   origAltRoot,
			warmFork:   forkContent,
			warmParent: "",
			rewrite:    struct{ target, content string }{"orig", origContent},
			// The rewritten sibling now qualifies: the fork trims
			// against it instead of keeping the duplicated replay.
			wantParent: "orig-1111",
			wantFirst:  "continued question",
			wantMsgs:   2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			origPath, forkPath := writeLineageFixture(t,
				"orig-1111.jsonl", tt.warmOrig,
				"fork-2222.jsonl", tt.warmFork,
			)

			// Warm the memo and prove the warm-phase lineage state,
			// so a stale hit has a wrong decision to serve.
			warm, _, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, warm, 1)
			assert.Equal(t, tt.warmParent, warm[0].Session.ParentSessionID)

			target := origPath
			if tt.rewrite.target == "fork" {
				target = forkPath
			}
			info, err := os.Stat(target)
			require.NoError(t, err)
			beforeChangeTime, changeTimeOK := codexIndexChangeTime(target, info)
			require.Len(t, tt.rewrite.content, int(info.Size()))
			require.NoError(t, os.WriteFile(target, []byte(tt.rewrite.content), 0o644))
			require.NoError(t, os.Chtimes(target, info.ModTime(), info.ModTime()))
			if changeTimeOK {
				// Rapid rewrites can share a filesystem timestamp tick.
				// Establish the changed ctime that invalidates the memo
				// while keeping size and mtime unchanged.
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					require.NoError(c, os.Chtimes(target, info.ModTime(), info.ModTime()))
					current, err := os.Stat(target)
					require.NoError(c, err)
					changeTime, ok := codexIndexChangeTime(target, current)
					require.True(c, ok)
					assert.NotEqual(c, beforeChangeTime, changeTime)
				}, 2*time.Second, time.Millisecond)
			}
			restored, err := os.Stat(target)
			require.NoError(t, err)
			require.Equal(t, info.ModTime().UnixNano(), restored.ModTime().UnixNano())

			// The fork's lineage resolution is the observable: it is
			// what consumes the rewritten head's sniff.
			results, _, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tt.wantParent, results[0].Session.ParentSessionID)
			require.Len(t, results[0].Messages, tt.wantMsgs)
			assert.Equal(t, tt.wantFirst, firstMessageContent(results[0].Messages))
		})
	}
}

// Model a prior observation whose filesystem metadata collides with a newer
// same-size head. The full parser must validate bytes before using that memo.
func TestClaudeLineageSniffCacheRejectsStaleHeadWithMatchingMetadata(t *testing.T) {
	t.Parallel()
	original := lineageOriginalContent()
	origPath, forkPath := writeLineageFixture(t, "orig-1111.jsonl", original, "fork-2222.jsonl", lineageForkContent())
	warm, _, err := claudeParseFile(t.Context(), forkPath, "my_app", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, warm, 1)
	require.Equal(t, "orig-1111", warm[0].Session.ParentSessionID)
	// This is the memo a previous z9 head can leave when stat metadata has
	// coarse resolution. Retain all actual observed cache metadata.
	prior := strings.ReplaceAll(original, `"u1"`, `"z9"`)
	require.Len(t, prior, len(original))
	claudeSniffMu.Lock()
	cached, ok := claudeSniffCache[origPath]
	cached.headSHA = sha256.Sum256([]byte(prior))
	cached.sniff.rootUUID = "z9"
	claudeSniffCache[origPath] = cached
	claudeSniffMu.Unlock()
	require.True(t, ok, "full parse must warm the original's head")
	results, _, err := claudeParseFile(t.Context(), forkPath, "my_app", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", firstMessageContent(results[0].Messages))
}

func BenchmarkClaudeLineageSniffCacheHit(b *testing.B) {
	path := filepath.Join(b.TempDir(), "session.jsonl")
	content := lineageOriginalContent() + strings.Repeat(" ", 64<<10)
	require.NoError(b, os.WriteFile(path, []byte(content), 0o600))
	warm, err := claudeSniffHead(b.Context(), path)
	require.NoError(b, err)
	require.True(b, warm.ok)
	b.ResetTimer()
	for b.Loop() {
		sniff, err := claudeSniffHead(b.Context(), path)
		if err != nil || !sniff.ok {
			require.FailNow(b, fmt.Sprint("sniff cache lost the transcript root", err))
		}
	}
}

func TestClaudeLineageSniffGivesUpAfterBoundedPreamble(t *testing.T) {
	t.Parallel()
	// A fork whose bg root sits past the sniff bound fails open: the
	// resolver must not scan unbounded preamble looking for a chain
	// root.
	var preamble []string
	for i := range 400 {
		preamble = append(preamble,
			fmt.Sprintf(`{"type":"summary","summary":"noise %d","leafUuid":"leaf-%d"}`, i, i))
	}
	forkLines := append([]string(nil), preamble...)
	forkLines = append(forkLines,
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "bg", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "bg", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "bg", "continued question"),
	)
	forkContent := strings.Join(forkLines, "\n") + "\n"
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", forkContent,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Equal(t, "first question", firstMessageContent(results[0].Messages))
}

// lineageDerivedFromLine mirrors the derived-from record Claude Code
// writes ahead of a forked transcript's replayed chain. Each link is a
// "via:id" pair; earlier links are inherited from the original.
func lineageDerivedFromLine(sessionID string, links ...string) string {
	var sessions []string
	for _, link := range links {
		via, id, _ := strings.Cut(link, ":")
		sessions = append(sessions, fmt.Sprintf(
			`{"type":"claude_code_session","id":%q,"via":%q}`, id, via))
	}
	return fmt.Sprintf(
		`{"type":"derived-from","v":1,"sessionId":%q,"sessions":[%s]}`,
		sessionID, strings.Join(sessions, ","),
	)
}

// compactedOriginalContent is an original whose conversation was
// compacted: the chain restarts at a new root c1 that carries no
// parentUuid, after the pre-compaction turns.
func compactedOriginalContent() string {
	return strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
		lineageUserLine("c1", "", "2026-01-01T10:30:00Z", "orig-1111", "", "compacted summary"),
		lineageAssistantLine("a2", "c1", "2026-01-01T10:30:05Z", "orig-1111", "", "msg_02", "post-compaction answer", 5),
		lineageUserLine("u9", "a2", "2026-01-01T12:00:00Z", "orig-1111", "", "original kept going"),
	}, "\n") + "\n"
}

// compactedForkContent backgrounds the compacted original after a2:
// the fork replays the post-compaction chain, whose root c1 is not the
// original's root, so sibling election finds no ancestor.
func compactedForkContent(derivedFrom ...string) string {
	lines := append([]string(nil), derivedFrom...)
	lines = append(lines,
		lineageUserLine("c1", "", "2026-01-01T10:30:00Z", "fork-2222", "bg", "compacted summary"),
		lineageAssistantLine("a2", "c1", "2026-01-01T10:30:05Z", "fork-2222", "bg", "msg_02", "post-compaction answer", 5),
		lineageUserLine("u3", "a2", "2026-01-01T11:00:00Z", "fork-2222", "bg", "fork question"),
		lineageAssistantLine("a3", "u3", "2026-01-01T11:00:05Z", "fork-2222", "bg", "msg_03", "fork answer", 7),
	)
	return strings.Join(lines, "\n") + "\n"
}

func TestClaudeRecordedForkAfterCompactionTrimsAndLinksParent(t *testing.T) {
	t.Parallel()
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", compactedOriginalContent(),
		"fork-2222.jsonl", compactedForkContent(
			lineageDerivedFromLine("fork-2222", "fork:orig-1111"),
		),
	)

	results, excluded, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, excluded)
	sess := results[0].Session
	assert.Equal(t, "orig-1111", sess.ParentSessionID)
	assert.Equal(t, RelContinuation, sess.RelationshipType)
	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, "fork question", msgs[0].Content)
	assert.Equal(t, "fork answer", msgs[1].Content)
}

func TestClaudeRecordedForkWithoutBackgroundStampLinksNearestParent(t *testing.T) {
	t.Parallel()
	// A non-bg fork carries no stamp for sibling election to anchor on,
	// and inherits its original's own fork link ahead of the new one.
	fork := strings.ReplaceAll(lineageForkContent(), `"sessionKind":"bg",`, "")
	fork = lineageDerivedFromLine("fork-2222",
		"subprocess:launcher-0000", "fork:grand-0000", "fork:orig-1111",
		"subprocess:launcher-0000",
	) + "\n" + fork
	_, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", fork,
	)

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", results[0].Messages[0].Content)
}

func TestClaudeRecordedForkWithoutParentTranscriptLinksUntrimmed(t *testing.T) {
	t.Parallel()
	// Without the parent transcript the replayed turns exist nowhere
	// else in the archive, so they stay; the recorded link still holds.
	dir := t.TempDir()
	forkPath := filepath.Join(dir, "fork-2222.jsonl")
	fork := lineageDerivedFromLine("fork-2222", "fork:orig-1111") + "\n" + lineageForkContent()
	require.NoError(t, os.WriteFile(forkPath, []byte(fork), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	assert.Equal(t, RelContinuation, results[0].Session.RelationshipType)
	assert.Len(t, results[0].Messages, 4)
}

func TestClaudeDerivedFromWithoutForkLinkKeepsSiblingBehavior(t *testing.T) {
	t.Parallel()
	newer := strings.Replace(
		lineageDerivedFromLine("fork-2222", "fork:other-9999"), `"v":1`, `"v":2`, 1)
	for name, record := range map[string]string{
		"subprocess":    lineageDerivedFromLine("fork-2222", "subprocess:other-9999"),
		"compact":       lineageDerivedFromLine("fork-2222", "compact:fork-2222"),
		"resume":        lineageDerivedFromLine("fork-2222", "resume:fork-2222"),
		"newer version": newer,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, forkPath := writeLineageFixture(t,
				"orig-1111.jsonl", compactedOriginalContent(),
				"fork-2222.jsonl", compactedForkContent(record),
			)
			require.NoError(t, os.WriteFile(
				filepath.Join(filepath.Dir(forkPath), "other-9999.jsonl"),
				[]byte(compactedOriginalContent()), 0o644))

			results, _, err := claudeParseFile(t.Context(),
				forkPath, "my_app", "local",
				claudeParseOptions{siblingLineage: true},
			)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Empty(t, results[0].Session.ParentSessionID)
			assert.Len(t, results[0].Messages, 4)
		})
	}
}

func TestClaudeRecordedForkFindsParentInAnotherProjectDir(t *testing.T) {
	t.Parallel()
	// A fork started from a worktree lands in that worktree's project
	// directory, apart from the original's.
	root := t.TempDir()
	origDir := filepath.Join(root, "-home-user-proj")
	forkDir := filepath.Join(root, "-home-user-proj-worktree")
	require.NoError(t, os.MkdirAll(origDir, 0o755))
	require.NoError(t, os.MkdirAll(forkDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(origDir, "orig-1111.jsonl"),
		[]byte(compactedOriginalContent()), 0o644))
	forkPath := filepath.Join(forkDir, "fork-2222.jsonl")
	require.NoError(t, os.WriteFile(forkPath, []byte(compactedForkContent(
		lineageDerivedFromLine("fork-2222", "fork:orig-1111"),
	)), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "fork question", results[0].Messages[0].Content)
}

func TestClaudeDerivedFromClearAfterForkIsUnrelated(t *testing.T) {
	t.Parallel()
	// /clear in a forked session starts unrelated work that inherits
	// the fork's provenance; it must not join the original's chain.
	cleared := strings.Join([]string{
		lineageDerivedFromLine("clear-3333",
			"fork:orig-1111", "subprocess:launcher-0000", "clear:fork-2222"),
		lineageUserLine("n1", "", "2026-01-01T12:00:00Z", "clear-3333", "", "new topic"),
		lineageAssistantLine("n2", "n1", "2026-01-01T12:00:05Z", "clear-3333", "", "msg_n", "new answer", 3),
	}, "\n") + "\n"
	_, clearedPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"clear-3333.jsonl", cleared,
	)

	results, _, err := claudeParseFile(t.Context(),
		clearedPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Empty(t, results[0].Session.ParentSessionID)
	assert.Len(t, results[0].Messages, 2)
}

func TestClaudeBackgroundForkIgnoresRecordedDescendant(t *testing.T) {
	t.Parallel()
	// An older background fork carries no record; newer forks of it,
	// and forks of those, record their parents and hold all of its
	// entries. Electing a descendant would drop the background fork's
	// turns from both.
	origPath, forkPath := writeLineageFixture(t,
		"orig-1111.jsonl", lineageOriginalContent(),
		"fork-2222.jsonl", lineageForkContent(),
	)
	child := strings.ReplaceAll(lineageForkContent(), "fork-2222", "child-3333")
	child = strings.ReplaceAll(child, `"sessionKind":"bg",`, "")
	child = lineageDerivedFromLine("child-3333", "fork:fork-2222") + "\n" + child +
		lineageUserLine("u3", "a2", "2026-01-01T12:00:00Z", "child-3333", "", "child question") + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(origPath), "child-3333.jsonl"), []byte(child), 0o644))
	grandchild := strings.ReplaceAll(child, "child-3333", "grand-4444")
	grandchild = strings.Replace(grandchild,
		lineageDerivedFromLine("grand-4444", "fork:fork-2222"),
		lineageDerivedFromLine("grand-4444", "fork:fork-2222", "fork:child-3333"), 1)
	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(origPath), "grand-4444.jsonl"), []byte(grandchild), 0o644))

	results, _, err := claudeParseFile(t.Context(),
		forkPath, "my_app", "local",
		claudeParseOptions{siblingLineage: true},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	require.Len(t, results[0].Messages, 2)
	assert.Equal(t, "continued question", results[0].Messages[0].Content)

	siblings, err := claudeLineageCaptureSiblings(t.Context(), forkPath)
	require.NoError(t, err)
	assert.Equal(t, []string{origPath}, siblings)
}

func TestClaudeLaunchedChildListsLauncher(t *testing.T) {
	t.Parallel()
	record := `{"type":"derived-from","v":%d,"sessions":[{"id":"launcher","via":"subprocess","started":"%s"}]}` + "\n"
	for _, tt := range []struct {
		name, prefix, suffix, launcher string
		known                          bool
	}{
		{"leading record", fmt.Sprintf(record, 1, "child"), "", "launcher", true},
		{"appended record", "", fmt.Sprintf(record, 1, "child"), "launcher", true},
		{"another session's record", fmt.Sprintf(record, 1, "other"), "", "", true},
		{"unsupported version", fmt.Sprintf(record, 2, "child"), "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, path := writeLineageFixture(t, "other.jsonl", "", "child.jsonl", tt.prefix+lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "child", "", "hello")+"\n"+tt.suffix)
			results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tt.launcher, results[0].Session.LauncherSessionID)
			assert.Equal(t, tt.launcher != "", results[0].Session.RelationshipType == RelSubagent)
			assert.Equal(t, tt.known, results[0].Session.LauncherHintKnown)
		})
	}
}

func TestClaudeLauncherHintDoesNotReclassifyInFileFork(t *testing.T) {
	t.Parallel()
	record := `{"type":"derived-from","v":1,"sessionId":"child","sessions":[{"id":"launcher","via":"subprocess","started":"child"}]}`
	lines := []string{
		record,
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "child", "", "root"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "child", "", "m1", "root reply", 1),
		lineageUserLine("u2", "a1", "2026-01-01T10:01:00Z", "child", "", "main one"),
		lineageAssistantLine("a2", "u2", "2026-01-01T10:01:05Z", "child", "", "m2", "main reply one", 1),
		lineageUserLine("u3", "a2", "2026-01-01T10:02:00Z", "child", "", "main two"),
		lineageAssistantLine("a3", "u3", "2026-01-01T10:02:05Z", "child", "", "m3", "main reply two", 1),
		lineageUserLine("u4", "a3", "2026-01-01T10:03:00Z", "child", "", "main three"),
		lineageAssistantLine("a4", "u4", "2026-01-01T10:03:05Z", "child", "", "m4", "main reply three", 1),
		lineageUserLine("u5", "a4", "2026-01-01T10:04:00Z", "child", "", "main four"),
		lineageUserLine("b1", "a1", "2026-01-01T10:05:00Z", "child", "", "branch prompt"),
		lineageAssistantLine("b2", "b1", "2026-01-01T10:05:05Z", "child", "", "mb", "branch reply", 1),
	}
	_, path := writeLineageFixture(t, "unused.jsonl", "", "child.jsonl", strings.Join(lines, "\n")+"\n")
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, RelSubagent, results[0].Session.RelationshipType)
	assert.Equal(t, "launcher", results[0].Session.LauncherSessionID)
	assert.Equal(t, RelFork, results[1].Session.RelationshipType)
	assert.Equal(t, "child", results[1].Session.ParentSessionID)
}

func TestClaudeMarkedForkTagsCopiesWithoutParentTranscript(t *testing.T) {
	copied := func(line string) string {
		return strings.Replace(line, `"sessionId":"fork"`, `"sessionId":"fork","forkedFrom":{"sessionId":"parent"}`, 1)
	}
	launch := func(uuid, parent, id, command string, input, output int) string {
		return fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T10:00:05Z","sessionId":"fork","message":{"id":"m-%s","content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":%q}}],"usage":{"input_tokens":%d,"output_tokens":%d}}}`, uuid, parent, uuid, id, command, input, output)
	}
	result := func(uuid, parent, id, session string) string {
		return fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T10:00:06Z","sessionId":"fork","message":{"content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}}`, uuid, parent, id, `{"type":"result","session_id":"`+session+`"}`)
	}
	content := strings.Join([]string{
		copied(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork", "", "<ide_opened_file>README</ide_opened_file> copied prompt")),
		copied(`{"type":"attachment","uuid":"h1","parentUuid":"u1","timestamp":"2026-01-01T10:00:01Z","sessionId":"fork","attachment":{"type":"hook_success","stdout":"copied hook"}}`),
		copied(launch("a1", "h1", "c1", "claude -p 'old'", 500, 20)),
		copied(result("r1", "a1", "c1", "77777777-7777-4777-8777-777777777777")),
		lineageUserLine("u2", "r1", "2026-01-01T10:01:00Z", "fork", "", "own prompt"),
		launch("a2", "u2", "c2", "claude -p 'new'", 10, 7),
		result("r2", "a2", "c2", "88888888-8888-4888-8888-888888888888"),
	}, "\n") + "\n"
	_, path := writeLineageFixture(t, "unused.jsonl", "", "fork.jsonl", content)
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "parent", results[0].Session.ParentSessionID)
	assert.Equal(t, []string{"88888888-8888-4888-8888-888888888888"}, results[0].Session.LaunchedRuns)
	var untagged, tagged []string
	for _, m := range results[0].Messages {
		if m.SourceType == "fork_replay" || m.SourceSubtype == "fork_replay" {
			tagged = append(tagged, m.Content)
		} else {
			untagged = append(untagged, m.Content)
		}
	}
	assert.Contains(t, strings.Join(tagged, "|"), "copied prompt")
	assert.Contains(t, strings.Join(tagged, "|"), "copied hook")
	assert.Equal(t, "own prompt", untagged[0])
	assert.NotContains(t, strings.Join(untagged, "|"), "copied")
	assert.Len(t, tagged, 5)
	assert.Equal(t, "own prompt", results[0].Session.FirstMessage)
	assert.Equal(t, 7, results[0].Session.TotalOutputTokens)
	assert.Equal(t, 10, results[0].Session.PeakContextTokens)
}

func TestClaudeMarkedForkWithoutOwnRecordsKeepsSessionBounds(t *testing.T) {
	t.Parallel()
	content := strings.Replace(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork", "", "copied prompt"), `"sessionId":"fork"`, `"sessionId":"fork","forkedFrom":{"sessionId":"parent"}`, 1) + "\n"
	_, path := writeLineageFixture(t, "unused.jsonl", "", "fork.jsonl", content)
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	want := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, want, results[0].Session.StartedAt)
	assert.Equal(t, want, results[0].Session.EndedAt)
}

func TestClaudeMarkedForkMetaRowDoesNotEndCopiedRun(t *testing.T) {
	mark := func(line string) string {
		return strings.Replace(line, `"sessionId":"fork"`, `"sessionId":"fork","forkedFrom":{"sessionId":"parent"}`, 1)
	}
	meta := `{"type":"user","uuid":"meta1","parentUuid":"a1","timestamp":"2026-01-01T10:00:06Z","sessionId":"fork","isMeta":true,"message":{"content":"copied metadata"}}`
	content := strings.Join([]string{
		mark(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork", "", "copied prompt one")),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork", "", "m1", "copied reply", 1),
		meta,
		mark(lineageUserLine("u2", "meta1", "2026-01-01T10:00:07Z", "fork", "", "copied prompt two")),
		lineageUserLine("u3", "u2", "2026-01-01T10:01:00Z", "fork", "", "own prompt"),
	}, "\n") + "\n"
	_, path := writeLineageFixture(t, "unused.jsonl", "", "fork.jsonl", content)
	results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	byUUID := make(map[string]ParsedMessage, len(results[0].Messages))
	for _, message := range results[0].Messages {
		byUUID[message.SourceUUID] = message
	}
	assert.Equal(t, "fork_replay", byUUID["u2"].SourceSubtype)
}

func TestClaudeMarkedForkRunEndsAtOwnEntry(t *testing.T) {
	t.Parallel()
	mark := func(line, parent string) string {
		return strings.Replace(line, `"sessionId":"c"`, `"sessionId":"c","forkedFrom":{"sessionId":"`+parent+`"}`, 1)
	}
	toolUse := `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"c","message":{"id":"m1","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}`
	toolResult := `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-01-01T10:00:06Z","sessionId":"c","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`
	for _, tt := range []struct {
		name   string
		parent string
		lines  []string
		own    []string
	}{
		{"unmarked assistant between markers", "b", []string{
			mark(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "first"), "a"),
			lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "answer", 1),
			mark(lineageUserLine("u2", "a1", "2026-01-01T10:01:00Z", "c", "", "second"), "b"),
			lineageUserLine("u3", "u2", "2026-01-01T10:02:00Z", "c", "", "third"),
		}, []string{"third"}},
		{"unmarked tool result", "parent", []string{
			mark(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "first"), "grandparent"),
			mark(toolUse, "grandparent"),
			toolResult,
			mark(lineageUserLine("u2", "r1", "2026-01-01T10:01:00Z", "c", "", "second"), "parent"),
			lineageUserLine("u3", "u2", "2026-01-01T10:02:00Z", "c", "", "third"),
		}, []string{"third"}},
		{"queued prompt ends the run", "parent", []string{
			mark(lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "copied prompt"), "parent"),
			mark(lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "c", "", "m1", "copied answer", 1), "parent"),
			lineageQueuedCommandLine("2026-01-01T10:01:00Z", "c", "queued prompt"),
			lineageAssistantLine("a2", "a1", "2026-01-01T10:01:05Z", "c", "", "m2", "own answer", 1),
		}, []string{"queued prompt", "own answer"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, path := writeLineageFixture(t, "unused.jsonl", "", "c.jsonl", strings.Join(tt.lines, "\n")+"\n")
			results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{siblingLineage: true})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tt.parent, results[0].Session.ParentSessionID)
			for _, m := range results[0].Messages {
				tagged := m.SourceSubtype == "fork_replay" || m.SourceType == "fork_replay"
				assert.Equal(t, !slices.Contains(tt.own, m.Content), tagged, m.Content)
			}
		})
	}
}

func TestClaudeAppendedForkLineageForcesFullParse(t *testing.T) {
	t.Parallel()
	initial := lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "c", "", "first") + "\n"
	for _, tt := range []struct {
		name, line string
		fullParse  bool
	}{
		{"forkedFrom marker", `{"type":"user","uuid":"u3","parentUuid":"u1","timestamp":"2026-01-01T10:01:00Z","sessionId":"c","forkedFrom":{"sessionId":"parent"},"message":{"content":"copied"}}`, true},
		{"derived-from record", `{"type":"derived-from","v":1,"sessions":[]}`, true},
		{"plain turn", lineageUserLine("u3", "u1", "2026-01-01T10:01:00Z", "c", "", "own"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, path := writeLineageFixture(t, "unused.jsonl", "", "c.jsonl", initial+tt.line+"\n")
			_, _, _, _, err := claudeParseSessionFrom(t.Context(), path, int64(len(initial)), claudeIncrementalScan{
				startOrdinal:  1,
				lastEntryUUID: "u1",
				stored:        claudeStoredIdentity{agentLabel: "a", entrypoint: "e", sessionKind: "k"},
			})
			if tt.fullParse {
				assert.ErrorIs(t, err, ErrClaudeIncrementalNeedsFullParse)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestClaudeRecordedForkWithBranchesTagsCopiedPrefixWhenTrimFailsOpen(t *testing.T) {
	t.Parallel()
	parent := strings.Join([]string{
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "orig-1111", "", "<ide_opened_file>README</ide_opened_file>first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "orig-1111", "", "msg_01", "first answer", 20),
	}, "\n") + "\n"
	// Two own branches hang off the copied prefix, so the trim fails open.
	fork := strings.Join([]string{
		lineageDerivedFromLine("fork-2222", "fork:orig-1111"),
		lineageUserLine("u1", "", "2026-01-01T10:00:00Z", "fork-2222", "", "<ide_opened_file>README</ide_opened_file>first question"),
		lineageAssistantLine("a1", "u1", "2026-01-01T10:00:05Z", "fork-2222", "", "msg_01", "first answer", 20),
		lineageUserLine("u2", "a1", "2026-01-01T11:00:00Z", "fork-2222", "", "branch one"),
		lineageUserLine("u3", "a1", "2026-01-01T11:30:00Z", "fork-2222", "", "branch two"),
	}, "\n") + "\n"
	_, forkPath := writeLineageFixture(t, "orig-1111.jsonl", parent, "fork-2222.jsonl", fork)

	results, _, err := claudeParseFile(t.Context(), forkPath, "my_app", "local", claudeParseOptions{siblingLineage: true})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "orig-1111", results[0].Session.ParentSessionID)
	got := map[string]string{}
	gotSourceType := map[string]string{}
	for _, m := range results[0].Messages {
		got[m.Content] = m.SourceSubtype
		gotSourceType[m.SourceUUID] = m.SourceType
	}
	assert.Equal(t, "fork_replay", got["first question"])
	assert.Equal(t, "fork_replay", got["first answer"])
	assert.Equal(t, SourceForkReplay, gotSourceType["u1:ide-context"])
	assert.Empty(t, got["branch one"])
	assert.Empty(t, got["branch two"])
}
