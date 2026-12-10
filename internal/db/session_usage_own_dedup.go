package db

import (
	"context"

	"go.kenn.io/agentsview/internal/activity"
)

// OwnSnapshotDedupOutput returns the output tokens GetSessionUsage deducts
// from a session's stored total for duplicate Claude snapshots, counting only
// the session's own rows. A fork's stored total leaves copied (fork_replay)
// rows out, so they must neither survive nor be dropped in this selection.
// replayOrdinals names the session's copied message ordinals.
func OwnSnapshotDedupOutput(
	ctx context.Context, rows []activity.UsageRow,
	replayOrdinals map[int64]struct{},
) (int, error) {
	own := make([]activity.UsageRow, 0, len(rows))
	for _, r := range rows {
		if r.ClaudeMessageID != "" {
			if _, copied := replayOrdinals[r.MessageOrdinal]; copied {
				continue
			}
		}
		own = append(own, r)
	}
	mask, _, _, err := activity.ClaudeSnapshotSurvivorSelectionContext(ctx, own)
	if err != nil {
		return 0, err
	}
	dropped := 0
	for i, keep := range mask {
		if !keep {
			dropped += own[i].OutputTokens
		}
	}
	return dropped, nil
}
