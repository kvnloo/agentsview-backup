package db

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"go.kenn.io/agentsview/internal/export"
)

func TestClearUntrustedTouchPaths(t *testing.T) {
	local := func() export.ProjectReference {
		return export.ProjectReference{Identity: &export.ProjectIdentity{Kind: export.ProjectKindMachineRoot, RootKey: "root", RepositoryKey: "repo"}, Worktree: export.WorktreeReference{WorktreeKey: "wt", RepositoryKey: "repo"}, LocalAncestorRootKeys: []string{"parent", "other"}}
	}
	remote := func() export.ProjectReference {
		return export.ProjectReference{ProjectKey: "project", Identity: &export.ProjectIdentity{Kind: export.ProjectKindGitRemote, Key: "remote", NormalizedRemote: "example/repo", RootKey: "root", RepositoryKey: "remote-repo"}, Worktree: export.WorktreeReference{WorktreeKey: "wt", RepositoryKey: "remote-repo"}, LocalAncestorRootKeys: []string{"parent", "other"}}
	}
	for _, key := range []string{"root", "repo", "wt", "parent"} {
		got, changed := clearUntrustedTouchPaths([]export.ProjectReference{local()}, false, map[string]bool{key: true})
		if !changed || len(got) != 0 {
			t.Fatalf("local %s: %#v, %v", key, got, changed)
		}
	}
	original := remote()
	got, changed := clearUntrustedTouchPaths([]export.ProjectReference{remote()}, false, map[string]bool{"root": true, "parent": true, "wt": true})
	if !changed || len(got) != 1 || got[0].Identity.RootKey != "" || got[0].Worktree.WorktreeKey != "" || !reflect.DeepEqual(got[0].LocalAncestorRootKeys, []string{"other"}) || got[0].Identity.Key != original.Identity.Key || got[0].Identity.NormalizedRemote != original.Identity.NormalizedRemote || got[0].Identity.RepositoryKey != original.Identity.RepositoryKey {
		t.Fatalf("remote: %#v", got)
	}
	got, changed = clearUntrustedTouchPaths([]export.ProjectReference{local(), remote()}, true, nil)
	if !changed || len(got) != 1 || got[0].Identity.RootKey != "" || got[0].Worktree.WorktreeKey != "" || got[0].LocalAncestorRootKeys != nil || got[0].Identity.Key != "remote" {
		t.Fatalf("untrusted: %#v", got)
	}
	original = remote()
	got, changed = clearUntrustedTouchPaths([]export.ProjectReference{remote()}, false, map[string]bool{"unrelated": true})
	if changed || !reflect.DeepEqual(got[0], original) {
		t.Fatalf("unchanged: %#v", got)
	}
}

func TestUpgradePathTouchesTransaction(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	err := db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent) VALUES ('changed','p','local','codex'),('kept','p','B','codex'); INSERT INTO messages(id,session_id,ordinal,role,content) VALUES (1,'changed',0,'assistant',''),(2,'kept',0,'assistant',''); INSERT INTO pg_sync_state(key,value) VALUES ('artifact_origin_id','origin'); INSERT INTO tool_calls(id,message_id,session_id,tool_name,category,repository_touches) VALUES (1,1,'changed','read','read','[{"identity":{"kind":"machine_root","root_key":"bad","repository_key":"r"},"worktree":{"relationship":"unknown"},"checkout":{"state":"unknown"}}]'),(2,2,'kept','read','read','[{"identity":{"kind":"machine_root","root_key":"bad","repository_key":"r"},"worktree":{"relationship":"unknown"},"checkout":{"state":"unknown"}}]')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	state := &pathEvidenceUpgrade{contestedKeys: map[string]map[string]bool{"local": {"bad": true}}}
	rollback := errors.New("rollback")
	err = db.Update(ctx, func(tx *sql.Tx) error {
		if err := upgradePathTouches(ctx, tx, state); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	var raw string
	if err := db.Reader().QueryRow(ctx, `SELECT repository_touches FROM tool_calls WHERE id=1`).Scan(&raw); err != nil || raw == "" {
		t.Fatalf("rollback: %q %v", raw, err)
	}
	if err := db.Update(ctx, func(tx *sql.Tx) error { return upgradePathTouches(ctx, tx, state) }); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.Reader().QueryRow(ctx, `SELECT COUNT(*) FROM tool_calls WHERE id=1 AND repository_touches IS NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("cleared: %d %v", count, err)
	}
	if err := db.Reader().QueryRow(ctx, `SELECT COUNT(*) FROM artifact_export_queue WHERE session_id='changed'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("queue: %d %v", count, err)
	}
	if err := db.Reader().QueryRow(ctx, `SELECT COUNT(*) FROM tool_calls WHERE id=2 AND repository_touches IS NOT NULL`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("other machine: %d %v", count, err)
	}
}
