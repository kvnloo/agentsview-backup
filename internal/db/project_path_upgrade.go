package db

import (
	"context"
	"database/sql"
	"fmt"
)

func markProjectPathEvidenceCurrent(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO stats(key, value) VALUES ('project_path_evidence_v1', '1')`)
	return err
}

func (db *DB) upgradeProjectPathEvidence(ctx context.Context) error {
	return db.Update(ctx, func(tx *sql.Tx) error {
		var marked bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats WHERE key = 'project_path_evidence_v1' AND value = '1')`).Scan(&marked); err != nil {
			return err
		}
		if marked {
			return nil
		}
		if !db.dataStale.Load() {
			var version int
			if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
				return err
			}
			if version < dataVersion {
				return fmt.Errorf("data version %d precedes current version %d", version, dataVersion)
			}
		}
		if err := db.upgradeProjectPathEvidenceTx(ctx, tx); err != nil {
			return err
		}
		return markProjectPathEvidenceCurrent(ctx, tx)
	})
}

// upgradeProjectPathEvidenceTx will rewrite legacy path evidence before marking it current.
func (db *DB) upgradeProjectPathEvidenceTx(ctx context.Context, tx *sql.Tx) error {
	return nil
}
