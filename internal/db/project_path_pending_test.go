package db

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestPendingProjectPathBlocksNonExactWriters(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "pending", Project: "original", Machine: "host", Agent: "codex", Cwd: "/old"}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO project_path_pending(session_id) VALUES ('pending')`)
		return err
	}))
	obs := export.ProjectIdentityObservation{SessionID: "pending", Project: "changed", Machine: "host", RootPath: "/new", GitRemote: "https://github.com/example/repo", SourceRecorded: true, ObservedAt: time.Now().UTC()}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		var beforeRoot, beforeProject, beforeRemote string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path, project, recorded_git_remote FROM session_project_identity_snapshots WHERE session_id='pending'`).Scan(&beforeRoot, &beforeProject, &beforeRemote))
		applied, promotion, err := d.upsertProjectIdentityObservationWithSnapshotProjectTxContext(ctx, tx, obs, "changed", false, true, false)
		require.NoError(t, err)
		require.False(t, applied)
		require.Nil(t, promotion)
		promotion, err = upsertSessionProjectIdentitySnapshotExec(ctx, tx, func(ctx context.Context, query string, args ...any) rowScanner {
			return tx.QueryRowContext(ctx, query, args...)
		}, obs, true, false)
		require.NoError(t, err)
		require.Nil(t, promotion)
		changed, err := applyOriginSessionTx(ctx, tx, originSessionScope{machine: "host"}, nil, RemoteOriginSessionIdentity{SessionID: "pending", Project: "changed", RootPath: "/new", GitRemote: "https://github.com/example/repo"})
		require.NoError(t, err)
		require.False(t, changed)
		var root, project, remote, sessionProject string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path, project, recorded_git_remote FROM session_project_identity_snapshots WHERE session_id='pending'`).Scan(&root, &project, &remote))
		require.Equal(t, beforeRoot, root)
		require.Equal(t, beforeProject, project)
		require.Equal(t, beforeRemote, remote)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT project FROM sessions WHERE id='pending'`).Scan(&sessionProject))
		require.Equal(t, "original", sessionProject)
		var count int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_identity_observations`).Scan(&count))
		require.Zero(t, count)
		return nil
	}))
}

func TestPendingProjectPathDoesNotAcceptDiscoveredEvidenceFromExactParse(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "pending-exact", Project: "original", Machine: "host", Agent: "codex", Cwd: "/recorded/sub "}))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO project_path_pending(session_id) VALUES ('pending-exact')`)
		return err
	}))
	obs := export.ProjectIdentityObservation{SessionID: "pending-exact", Project: "original", Machine: "host", RootPath: "/discovered", GitRemote: "https://github.com/example/repo", PathExact: true, ObservedAt: time.Now().UTC()}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		applied, promotion, err := d.upsertProjectIdentityObservationWithSnapshotProjectTxContext(ctx, tx, obs, "original", false, false, false)
		require.NoError(t, err)
		require.True(t, applied)
		require.Nil(t, promotion)
		var count int
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_identity_observations`).Scan(&count))
		require.Equal(t, 1, count)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_path_pending WHERE session_id = 'pending-exact'`).Scan(&count))
		require.Zero(t, count)
		var root, remote string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path, git_remote FROM session_project_identity_snapshots WHERE session_id='pending-exact'`).Scan(&root, &remote))
		require.Equal(t, "/recorded/sub ", root)
		require.Empty(t, remote)
		return nil
	}))
}

func TestPendingExactPathRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, cwd, resolution, oldRemote, recorded, wantRecorded string
		wantApplied                                              bool
	}{
		{"unusable cwd", "relative", "unknown", "", "", "", false},
		{"ambiguous without remote", "/recorded", "ambiguous", "", "", "", false},
		{"remote without source URL", "/recorded", "resolved", "github.com/example/old", "", "", true},
		{"different recorded remote", "/recorded", "resolved", "github.com/example/old", "https://github.com/example/new", "https://github.com/example/new", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "host", Agent: "codex", Cwd: tc.cwd}))
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path='', remote_resolution=?, normalized_remote=? WHERE session_id='s'`, tc.resolution, tc.oldRemote)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO project_path_pending(session_id) VALUES ('s')`)
				return err
			}))
			obs := export.ProjectIdentityObservation{SessionID: "s", Project: "p", Machine: "host", RootPath: "/discovered", GitRemote: tc.recorded, SourceRecorded: tc.recorded != "", PathExact: true, ObservedAt: time.Now().UTC()}
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				applied, promotion, err := d.upsertProjectIdentityObservationWithSnapshotProjectTxContext(ctx, tx, obs, "p", false, false, false)
				require.NoError(t, err)
				require.Equal(t, tc.wantApplied, applied)
				require.Nil(t, promotion)
				var pending, aggregates int
				var root, recorded string
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM project_path_pending WHERE session_id='s'`).Scan(&pending))
				require.Zero(t, pending)
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations`).Scan(&aggregates))
				if tc.wantApplied {
					require.Equal(t, 1, aggregates)
				} else {
					require.Zero(t, aggregates)
				}
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path, recorded_git_remote FROM session_project_identity_snapshots WHERE session_id='s'`).Scan(&root, &recorded))
				if tc.wantApplied {
					require.Equal(t, tc.cwd, root)
				} else {
					require.Empty(t, root)
				}
				require.Equal(t, tc.wantRecorded, recorded)
				return nil
			}))
		})
	}
}

func TestPendingExactRecordedRemote(t *testing.T) {
	for _, resolution := range []string{"ambiguous", "resolved"} {
		t.Run(resolution, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "host", Agent: "codex", Cwd: "/recorded/sub "}))
			remote := "https://github.com/example/repo"
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if resolution == "resolved" {
					_, err := tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path='', worktree_root_path='', remote_resolution='resolved', git_remote=?, normalized_remote='github.com/example/repo', key='old-key' WHERE session_id='s'`, remote)
					if err != nil {
						return err
					}
				} else {
					_, err := tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path='', worktree_root_path='', remote_resolution='ambiguous', git_remote='', normalized_remote='', key='' WHERE session_id='s'`)
					if err != nil {
						return err
					}
				}
				if resolution == "ambiguous" {
					_, err := tx.ExecContext(ctx, `INSERT INTO project_identity_observations (project, machine, observed_at, remote_resolution, source_archive_id) VALUES ('p', 'host', '2020-01-01T00:00:00Z', 'ambiguous', 'imported')`)
					if err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO project_path_pending(session_id) VALUES ('s')`)
				return err
			}))
			obs := export.ProjectIdentityObservation{SessionID: "s", Project: "p", Machine: "host", RootPath: "/discovered", GitRemote: remote, SourceRecorded: true, PathExact: true}
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				applied, promotion, err := d.upsertProjectIdentityObservationWithSnapshotProjectTxContext(ctx, tx, obs, "p", false, false, false)
				require.NoError(t, err)
				require.True(t, applied)
				require.Nil(t, promotion)
				var root, worktree, gotRemote, key string
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT root_path, worktree_root_path, git_remote, key FROM session_project_identity_snapshots WHERE session_id='s'`).Scan(&root, &worktree, &gotRemote, &key))
				require.Equal(t, "/recorded/sub ", root)
				require.Equal(t, root, worktree)
				require.Equal(t, remote, gotRemote)
				if resolution == "resolved" {
					require.Equal(t, "old-key", key)
				}
				var n int
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM project_identity_observations WHERE root_path='/recorded/sub '`).Scan(&n))
				require.Equal(t, 1, n)
				if resolution == "ambiguous" {
					var source, state string
					require.NoError(t, tx.QueryRowContext(ctx, `SELECT source_archive_id, remote_resolution FROM project_identity_observations WHERE project='p' AND machine='host' AND root_path='' AND git_remote=''`).Scan(&source, &state))
					require.Equal(t, "imported", source)
					require.Equal(t, "ambiguous", state)
				}
				return nil
			}))
		})
	}
}
