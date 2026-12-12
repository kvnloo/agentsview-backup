package db

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpgradePathObservations(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	require.NoError(t, db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO project_identity_observations(project,machine,root_path,git_remote,repository_path,worktree_root_path,worktree_name,remote_resolution,remote_candidate_count,observed_at,source_archive_id,key) VALUES
   ('p','A','/bad','remote','','','','resolved',1,'2020','import','remote-key'),
   ('p','A','','remote','','','','ambiguous',3,'2021','existing','remote-key'),
   ('p','A','/local','','','','','unknown',0,'2020','','local-key'),
   ('p','A','/good','','/bad','/bad','wt','unknown',0,'2020','','old-key'),
   ('p','B','/bad','','','','','unknown',0,'2020','','other-key')`)
		if err != nil {
			return err
		}
		state := &pathEvidenceUpgrade{contested: map[string]map[string]bool{"A": {"/bad": true, "/local": true}}, candidates: map[pathEvidenceCandidate]bool{}}
		require.NoError(t, upgradePathObservations(ctx, tx, state))
		var n, count int
		var archive, resolution, key, repo, wt, name, root string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*), source_archive_id, remote_resolution, remote_candidate_count, key FROM project_identity_observations WHERE machine='A' AND git_remote='remote'`).Scan(&n, &archive, &resolution, &count, &key))
		require.Equal(t, 1, n)
		require.Equal(t, "existing", archive)
		require.Equal(t, "ambiguous", resolution)
		require.Equal(t, 3, count)
		require.Equal(t, "remote-key", key)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT repository_path,worktree_root_path,worktree_name,key FROM project_identity_observations WHERE root_path='/good'`).Scan(&repo, &wt, &name, &key))
		require.Empty(t, repo)
		require.Empty(t, wt)
		require.Empty(t, name)
		require.NotEqual(t, "old-key", key)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path FROM project_identity_observations WHERE machine='B'`).Scan(&root))
		require.Equal(t, "/bad", root)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE root_path='/local'`).Scan(&n))
		require.Zero(t, n)
		return nil
	}))
}
