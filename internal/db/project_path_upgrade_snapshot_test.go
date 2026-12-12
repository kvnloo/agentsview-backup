package db

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClearOldProjectPathSnapshots(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	require.NoError(t, db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,cwd,data_version) VALUES ('a','p','A','codex','/work/repo ',225), ('b','p','B','codex','/work/repo',225)`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path='/work/repo', git_remote=CASE WHEN session_id='a' THEN 'https://github.com/example/repo' ELSE '' END, key='old' WHERE session_id IN ('a','b')`)
		if err != nil {
			return err
		}
		state, err := db.clearOldProjectPathSnapshots(ctx, tx)
		if err != nil {
			return err
		}
		require.True(t, state.contested["A"]["/work/repo"])
		require.False(t, state.contested["B"]["/work/repo"])
		require.True(t, state.candidates[pathEvidenceCandidate{"A", "/work/repo", "https://github.com/example/repo"}])
		var root, remote string
		var version, pending int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path,git_remote FROM session_project_identity_snapshots WHERE session_id='a'`).Scan(&root, &remote))
		require.Empty(t, root)
		require.Equal(t, "https://github.com/example/repo", remote)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT data_version FROM sessions WHERE id='a'`).Scan(&version))
		require.Equal(t, dataVersion-1, version)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_path_pending WHERE session_id='a'`).Scan(&pending))
		require.Equal(t, 1, pending)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path FROM session_project_identity_snapshots WHERE session_id='b'`).Scan(&root))
		require.Equal(t, "/work/repo", root)
		return nil
	}))
}
