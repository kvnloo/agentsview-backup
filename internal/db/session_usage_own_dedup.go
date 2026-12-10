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

// SessionSnapshotSelection selects the surviving Claude snapshot rows of one
// session and returns the survivor mask, each row's web search requests, and
// the output tokens GetSessionUsage deducts from the session's stored total
// for the rows it dropped. A session holding copied (fork_replay) rows takes
// that deduction from its own rows only (see OwnSnapshotDedupOutput).
func SessionSnapshotSelection(
	ctx context.Context, rows []activity.UsageRow,
	replayOrdinals map[int64]struct{},
) (mask []bool, webSearchRequests []int, deduped int, err error) {
	mask, _, webSearchRequests, err = activity.ClaudeSnapshotSurvivorSelectionContext(ctx, rows)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(replayOrdinals) > 0 {
		deduped, err = OwnSnapshotDedupOutput(ctx, rows, replayOrdinals)
		return mask, webSearchRequests, deduped, err
	}
	for i, keep := range mask {
		if !keep {
			deduped += rows[i].OutputTokens
		}
	}
	return mask, webSearchRequests, deduped, nil
}
