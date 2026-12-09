package parser

import (
	"regexp"
	"strings"
)

// SourceSubtypeHarnessMessage marks text delivered by a harness rather than typed by a user.
const SourceSubtypeHarnessMessage = "harness_message"

// IsHarnessDelivery reports whether a message counts as a harness delivery.
func IsHarnessDelivery(role RoleType, isSystem bool, subtype string) bool {
	return role == RoleUser && !isSystem && subtype == SourceSubtypeHarnessMessage
}

var stopHookOpening = regexp.MustCompile(`^<hook_prompt hook_run_id="stop:[^"]+">`)

var harnessSenderLine = regexp.MustCompile(`^\[T3 Code: (?:the agent in T3 thread ".+"(?: on linked environment ".+")? sent this message, not the user\.|scheduled task ".+" sent this prompt, not the user typing in this chat\.|this message came through T3 Code's tools, not from the user typing in this chat\.)\]$`)

var harnessPullRequestLine = regexp.MustCompile(`^(?:Update on pull request #[0-9]+ \(https?://[^ )]+\), which T3 Code is watching for you:|Pull request #[0-9]+ \(https?://[^ )]+\) was (?:merged|closed without merging).*?, so T3 Code stopped watching it\.(?: .*)?|T3 Code stopped watching pull request #[0-9]+ \(https?://[^ )]+\) because (?:it failed to read it from the host [0-9]+ times in a row\.|the T3 Code server cannot use the host: .+) .*)$`)

func isHarnessMessage(content string) bool {
	text := trimClaudeSystemMessagePrefix(content)
	if stopHookOpening.MatchString(text) && strings.HasSuffix(strings.TrimSpace(text), "</hook_prompt>") {
		return true
	}
	if _, message, wrapped := strings.Cut(text, "\n\nUser message:\n"); wrapped {
		text = message
	}
	line, _, _ := strings.Cut(text, "\n")
	return harnessSenderLine.MatchString(line) || strings.HasPrefix(text, "Delegated task node:delegated-task:") || strings.HasPrefix(text, "Delegated tasks node:delegated-task:") || harnessPullRequestLine.MatchString(line)
}

// CountsAsPrompt reports whether a message subtype can count as a typed prompt.
func CountsAsPrompt(subtype string) bool {
	return subtype != SourceSubtypeToolResult && subtype != SourceSubtypeHarnessMessage
}
