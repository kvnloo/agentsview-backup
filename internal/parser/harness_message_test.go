package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestHarnessMessages(t *testing.T) {
	deliveries := []string{
		`<hook_prompt hook_run_id="stop:abc">Keep working</hook_prompt>`,
		`[T3 Code: the agent in T3 thread "abc" sent this message, not the user.]` + "\nhello",
		`[T3 Code: the agent in T3 thread "abc" on linked environment "work" sent this message, not the user.]` + "\nhello",
		`[T3 Code: scheduled task "daily" sent this prompt, not the user typing in this chat.]` + "\nhello",
		`[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]` + "\nhello",
		`Delegated task node:delegated-task:abc in child thread xyz [completed]: done`,
		`Delegated tasks node:delegated-task:abc need input`,
		`Update on pull request #1 (https://example.com/pull/1), which T3 Code is watching for you:` + "\nupdated",
		`Pull request #1 (https://example.com/pull/1) was merged into main, so T3 Code stopped watching it.`,
		`Pull request #2 (https://example.com/pull/2) was closed without merging, so T3 Code stopped watching it. If it is reopened, call watch_pull_request to watch it again.`,
		`T3 Code stopped watching pull request #3 (https://example.com/pull/3) because it failed to read it from the host 5 times in a row. Check it yourself, and call watch_pull_request only if it is still open.`,
		`T3 Code stopped watching pull request #4 (https://example.com/pull/4) because the T3 Code server cannot use the host: missing credentials. Fix that on the server, then call watch_pull_request only if it is still open.`,
	}
	for i, text := range deliveries {
		message := text
		if i == 0 {
			message = " \ufeff" + text
		}
		assert.True(t, isHarnessMessage(message), text)
		assert.False(t, isHarnessMessage("Please quote: "+text), text)
	}
	assert.True(t, isHarnessMessage("Context handoff\n\nUser message:\n"+deliveries[1]))
	assert.False(t, isHarnessMessage("Please quote this transcript:\n\nUser message:\n"+deliveries[1]))
	for _, text := range []string{`<hook_prompt hook_run_id="start:abc">x</hook_prompt>`, `<hook_prompt hook_run_id="stop:abc">x</hook_prompt> trailing`, `[T3 Code: not the user.`, `[Note: ask the agent, not the user.]`, `[Bug: the banner shows for the admin, not the user]`, `[Other: scheduled task "daily" sent this prompt, not the user typing in this chat.]`, `Update on pull request #1 (bad), which T3 Code is watching for you:`} {
		assert.False(t, isHarnessMessage(text), text)
	}

	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			delivery := deliveries[0]
			if agent == "claude" {
				delivery = deliveries[1]
			}
			texts := []string{"A typed prompt", delivery}
			var lines []string
			for _, text := range texts {
				if agent == "claude" {
					lines = append(lines, testjsonl.ClaudeUserWithSessionIDJSON(text, "2026-01-01T00:00:00Z", "abc"))
				} else {
					lines = append(lines, testjsonl.CodexMsgJSON("user", text, "2026-01-01T00:00:00Z"))
				}
			}
			content := strings.Join(lines, "\n") + "\n"
			var count int
			var msgs []ParsedMessage
			if agent == "claude" {
				sess, parsed := runClaudeParserTest(t, "test.jsonl", content)
				count, msgs = sess.UserMessageCount, parsed
			} else {
				sess, parsed := runCodexParserTest(t, "test.jsonl", content, false)
				require.NotNil(t, sess)
				count, msgs = sess.UserMessageCount, parsed
			}
			assert.Equal(t, 1, count)
			path := createTestFile(t, "incremental.jsonl", content)
			var incremental []ParsedMessage
			var err error
			if agent == "claude" {
				incremental, _, _, err = callParseClaudeSessionFrom(path, 0, 0, "")
			} else {
				incremental, _, _, err = parseCodexTestSessionFrom(t, path, 0, 0, false)
			}
			require.NoError(t, err)
			require.Len(t, incremental, len(msgs))
			for i := range msgs {
				assert.Equal(t, msgs[i].SourceSubtype, incremental[i].SourceSubtype)
			}
			require.Len(t, msgs, len(texts))
			for i, msg := range msgs {
				assert.Equal(t, texts[i], msg.Content)
				assert.False(t, msg.IsSystem)
			}
		})
	}
	t.Run("queued command", func(t *testing.T) {
		message := queuedCommandMessage(claudeAttachment{prompt: "Delegated task node:delegated-task:abc [completed]: done"})
		assert.Equal(t, SourceSubtypeHarnessMessage, message.SourceSubtype)
		assert.Equal(t, 0, claudeProviderUserMessageCount([]ParsedMessage{message}))
	})
}

func TestIsHarnessReportPrefix(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"Delegated task node:delegated-task:abc [completed]: done":                                      true,
		"Delegated tasks node:delegated-task:abc need input":                                            true,
		"Update on pull request #1 (https://example.com/pull/1), which T3 Code is watching for you:\nx": true,
		"Please quote: Delegated task node:delegated-task:abc":                                          false,
		`[T3 Code: this message came through T3 Code's tools, not from the user typing in this chat.]`:   false,
		`<hook_prompt hook_run_id="stop:abc">x</hook_prompt>`:                                           false,
	} {
		assert.Equal(t, want, IsHarnessReportPrefix(text), text)
	}
}
