package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
)

func TestProjectPathUpgradeRecoversFoldersWithoutRecordedRemote(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	d, err := OpenIsolatedContext(ctx, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	id := func(folder string) string { return strings.Fields(folder)[0] }
	for _, folder := range []string{"/work/first ", "/work/second "} {
		require.NoError(t, d.UpsertSession(ctx, Session{ID: id(folder), Project: "p", Machine: "host", Agent: "codex", Cwd: folder}))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version=225; UPDATE session_project_identity_snapshots SET root_path=(SELECT rtrim(cwd) FROM sessions WHERE id=session_id), worktree_root_path=(SELECT rtrim(cwd) FROM sessions WHERE id=session_id), remote_resolution='resolved', git_remote='https://github.com/example/old', normalized_remote='github.com/example/old', key='old-key'; DELETE FROM stats WHERE key='project_path_evidence_v1'`)
		return err
	}))
	require.NoError(t, d.Close())
	d, err = OpenIsolatedContext(ctx, dbPath)
	require.NoError(t, err)
	var pending int
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT count(*) FROM project_path_pending`).Scan(&pending))
	require.Equal(t, 2, pending)
	for _, folder := range []string{"/work/first ", "/work/second "} {
		t.Run(folder, func(t *testing.T) {
			obs := export.ProjectIdentityObservation{SessionID: id(folder), Project: "p", Machine: "host", RootPath: "/discovered", PathExact: true}
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, obs))
			var root, remote, key string
			require.NoError(t, d.Reader().QueryRow(ctx, `SELECT root_path, git_remote, key FROM session_project_identity_snapshots WHERE session_id=?`, id(folder)).Scan(&root, &remote, &key))
			require.Equal(t, folder, root)
			require.Empty(t, remote)
			require.NotEqual(t, "old-key", key)
		})
	}
}

func TestProjectPathEvidenceOpenMarker(t *testing.T) {
	ctx := context.Background()
	for _, fresh := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "archive.db")
		var d *DB
		var err error
		if fresh {
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			d, err = OpenFreshIsolatedContext(ctx, path)
		} else {
			d, err = OpenIsolatedContext(ctx, path)
		}
		if err != nil {
			t.Fatal(err)
		}
		var marker string
		if err := d.Reader().QueryRow(ctx, `SELECT value FROM stats WHERE key = 'project_path_evidence_v1'`).Scan(&marker); err != nil || marker != "1" {
			t.Fatalf("fresh=%v: marker %q: %v", fresh, marker, err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProjectPathEvidenceOpenFailure(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := OpenIsolatedContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key = 'project_path_evidence_v1'; CREATE TRIGGER fail_path_marker BEFORE INSERT ON stats WHEN NEW.key = 'project_path_evidence_v1' BEGIN SELECT RAISE(ABORT, 'marker failure'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = OpenIsolatedContext(ctx, path)
	if err == nil {
		d.Close()
		t.Fatal("open succeeded despite marker failure")
	}
	if !strings.Contains(err.Error(), "upgrading project path evidence") {
		t.Fatal(err)
	}
}

func TestProjectPathEvidenceOldArchiveRollbackRetry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := OpenIsolatedContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	err = d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,cwd,data_version) VALUES ('a','p','A','codex','/work/repo ',225);
		UPDATE session_project_identity_snapshots SET root_path='/work/repo', git_remote='https://github.com/example/repo', key='old' WHERE session_id='a';
		DELETE FROM stats WHERE key='project_path_evidence_v1';
		CREATE TRIGGER fail_path_marker BEFORE INSERT ON stats WHEN NEW.key='project_path_evidence_v1' BEGIN SELECT RAISE(ABORT, 'marker failure'); END`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = OpenIsolatedContext(ctx, path)
	if err == nil {
		d.Close()
		t.Fatal("open succeeded despite marker failure")
	}
	if !strings.Contains(err.Error(), "marker failure") {
		t.Fatal(err)
	}
	raw, err := sql.Open(sqliteArchiveDriverName, makeDSN(path, false))
	if err != nil {
		t.Fatal(err)
	}
	var root string
	var pending, marker, version int
	if err := raw.QueryRowContext(ctx, `SELECT root_path FROM session_project_identity_snapshots WHERE session_id='a'`).Scan(&root); err != nil || root != "/work/repo" {
		t.Fatalf("rollback root %q: %v", root, err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM project_path_pending), (SELECT COUNT(*) FROM stats WHERE key='project_path_evidence_v1'), (SELECT data_version FROM sessions WHERE id='a')`).Scan(&pending, &marker, &version); err != nil || pending != 0 || marker != 0 || version != 225 {
		t.Fatalf("rollback pending=%d marker=%d version=%d: %v", pending, marker, version, err)
	}
	if _, err := raw.ExecContext(ctx, `DROP TRIGGER fail_path_marker`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = OpenIsolatedContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Reader().QueryRow(ctx, `SELECT root_path FROM session_project_identity_snapshots WHERE session_id='a'`).Scan(&root); err != nil || root != "" {
		t.Fatalf("upgraded root %q: %v", root, err)
	}
	if err := d.Reader().QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM project_path_pending), (SELECT COUNT(*) FROM stats WHERE key='project_path_evidence_v1'), (SELECT data_version FROM sessions WHERE id='a')`).Scan(&pending, &marker, &version); err != nil || pending != 1 || marker != 1 || version != dataVersion-1 {
		t.Fatalf("upgrade pending=%d marker=%d version=%d: %v", pending, marker, version, err)
	}
}
