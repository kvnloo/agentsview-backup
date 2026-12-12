package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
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

// pathEvidenceCandidate identifies an aggregate affected by a cleared snapshot.
type pathEvidenceCandidate struct{ machine, root, remote string }

type pathEvidenceUpgrade struct {
	contested     map[string]map[string]bool
	contestedKeys map[string]map[string]bool
	candidates    map[pathEvidenceCandidate]bool
	untrusted     map[string]bool
}

func (db *DB) upgradeProjectPathEvidenceTx(ctx context.Context, tx *sql.Tx) error {
	var populated bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions UNION ALL SELECT 1 FROM project_identity_observations LIMIT 1)`).Scan(&populated); err != nil {
		return err
	}
	if !populated {
		return nil
	}
	_, err := db.clearOldProjectPathSnapshots(ctx, tx)
	if err != nil {
		return err
	}
	// The observation and touch passes must run in this transaction before the marker.
	return fmt.Errorf("project path evidence upgrade is incomplete")
}

func (db *DB) clearOldProjectPathSnapshots(ctx context.Context, tx *sql.Tx) (*pathEvidenceUpgrade, error) {
	state := &pathEvidenceUpgrade{contested: map[string]map[string]bool{}, contestedKeys: map[string]map[string]bool{}, candidates: map[pathEvidenceCandidate]bool{}, untrusted: map[string]bool{}}
	scoped := map[string]bool{}
	for _, provider := range dataVersionScopes[225] {
		for _, agent := range parser.ProviderStoredAgents(provider) {
			scoped[string(agent)] = true
		}
	}
	addPath := func(machine, raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		p := raw
		// Drive paths use normalized separators; Unix paths retain literal backslashes.
		if len(p) >= 3 && p[1] == ':' {
			var ok bool
			p, ok = export.NormalizeStoredRootPath(p)
			if !ok {
				return
			}
		}
		for {
			old, oldOK := export.LegacyStoredRootPath(p)
			exact, exactOK := export.NormalizeStoredRootPath(p)
			if oldOK && exactOK && old != exact {
				if state.contested[machine] == nil {
					state.contested[machine] = map[string]bool{}
				}
				state.contested[machine][old] = true
			}
			next := path.Dir(p)
			if next == p || next == "." {
				break
			}
			p = next
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, machine, agent, data_version, cwd, start_cwd FROM sessions`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, machine, agent, cwd, start string
		var version int
		if err := rows.Scan(&id, &machine, &agent, &version, &cwd, &start); err != nil {
			rows.Close()
			return nil, err
		}
		if scoped[agent] && version < 225 {
			state.untrusted[id] = true
			continue
		}
		addPath(machine, cwd)
		addPath(machine, start)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `SELECT s.machine, t.file_path FROM tool_calls t JOIN sessions s ON s.id = t.session_id WHERE t.file_path LIKE '%\%' OR t.file_path LIKE '% /%' OR t.file_path LIKE '%/ %' OR t.file_path LIKE '% ' `)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var machine, p string
		if err := rows.Scan(&machine, &p); err != nil {
			rows.Close()
			return nil, err
		}
		addPath(machine, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	scope, err := loadExportArchiveScope(ctx, tx)
	if err != nil && !errors.Is(err, ErrArchiveIDMissing) && !errors.Is(err, ErrArchiveSaltMissing) {
		return nil, err
	}
	if err == nil {
		for machine, paths := range state.contested {
			scope.MachineID = machine
			state.contestedKeys[machine] = map[string]bool{}
			for p := range paths {
				a, b, c := export.LegacyLocalKeys(p, scope)
				for _, key := range []string{a, b, c} {
					if key != "" {
						state.contestedKeys[machine][key] = true
					}
				}
			}
		}
	}
	type snapshot struct{ id, machine, root, repo, wt, remote string }
	var clear []snapshot
	rows, err = tx.QueryContext(ctx, `SELECT session_id, machine, root_path, repository_path, worktree_root_path, git_remote FROM session_project_identity_snapshots`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s snapshot
		if err := rows.Scan(&s.id, &s.machine, &s.root, &s.repo, &s.wt, &s.remote); err != nil {
			rows.Close()
			return nil, err
		}
		paths := state.contested[s.machine]
		if state.untrusted[s.id] || paths[s.root] || paths[s.repo] || paths[s.wt] {
			clear = append(clear, s)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, s := range clear {
		state.candidates[pathEvidenceCandidate{s.machine, s.root, s.remote}] = true
		identity := export.BuildStoredProjectIdentity(export.ProjectIdentityInput{GitRemote: s.remote})
		_, err = tx.ExecContext(ctx, `UPDATE session_project_identity_snapshots SET root_path='', repository_path='', worktree_root_path='', worktree_name='', worktree_relationship='unknown', checkout_state='unknown', key=?, key_source=?, remote_resolution=CASE WHEN git_remote='' THEN 'unknown' ELSE remote_resolution END WHERE session_id=?`, identity.Key, identity.KeySource, s.id)
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO project_path_pending(session_id) VALUES (?)`, s.id); err != nil {
			return nil, err
		}
		if !db.dataStale.Load() && !state.untrusted[s.id] {
			if _, err = tx.ExecContext(ctx, `UPDATE sessions SET data_version=MIN(data_version, ?) WHERE id=?`, dataVersion-1, s.id); err != nil {
				return nil, err
			}
		}
	}
	if !db.dataStale.Load() {
		if err := invalidateStaleSkippedFiles(ctx, tx, dataVersion); err != nil {
			return nil, err
		}
	}
	return state, nil
}
