package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
