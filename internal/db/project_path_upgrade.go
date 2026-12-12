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
	state, err := db.clearOldProjectPathSnapshots(ctx, tx)
	if err != nil {
		return err
	}
	if err := upgradePathObservations(ctx, tx, state); err != nil {
		return err
	}
	if err := upgradePathTouches(ctx, tx, state); err != nil {
		return err
	}
	// Keep the guard until the remaining upgrade mechanisms are in place.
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

type pathObservation struct {
	id                                                                                                                                   int64
	session, archive, salt, project, machine, root, remote, remoteName, repo, name, worktree, relationship, checkout, branch, resolution string
	count                                                                                                                                int
	observed, normalized, keySource, key                                                                                                 string
	originalRoot                                                                                                                         string
	changed, deleted                                                                                                                     bool
}

func upgradePathObservations(ctx context.Context, tx *sql.Tx, state *pathEvidenceUpgrade) error {
	rows, err := tx.QueryContext(ctx, `SELECT rowid, session_id, source_archive_id, source_archive_salt, project, machine, root_path, git_remote, git_remote_name, repository_path, worktree_name, worktree_root_path, worktree_relationship, checkout_state, git_branch, remote_resolution, remote_candidate_count, observed_at, normalized_remote, key_source, key FROM project_identity_observations`)
	if err != nil {
		return err
	}
	var all []*pathObservation
	for rows.Next() {
		o := new(pathObservation)
		if err := rows.Scan(&o.id, &o.session, &o.archive, &o.salt, &o.project, &o.machine, &o.root, &o.remote, &o.remoteName, &o.repo, &o.name, &o.worktree, &o.relationship, &o.checkout, &o.branch, &o.resolution, &o.count, &o.observed, &o.normalized, &o.keySource, &o.key); err != nil {
			rows.Close()
			return err
		}
		o.originalRoot = o.root
		all = append(all, o)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	backed := map[pathEvidenceCandidate]bool{}
	rows, err = tx.QueryContext(ctx, `SELECT machine, root_path, git_remote FROM session_project_identity_snapshots`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c pathEvidenceCandidate
		if err := rows.Scan(&c.machine, &c.root, &c.remote); err != nil {
			rows.Close()
			return err
		}
		backed[c] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	type groupKey struct{ project, machine, remote string }
	groups := map[groupKey][]*pathObservation{}
	for _, o := range all {
		p := state.contested[o.machine]
		c := pathEvidenceCandidate{o.machine, o.root, o.remote}
		rootBad := state.candidates[c] || p[o.root]
		if rootBad && !backed[c] {
			o.changed = true
			if o.remote == "" && o.resolution != "ambiguous" {
				o.deleted = true
				continue
			}
			o.root, o.repo, o.worktree, o.name = "", "", "", ""
			o.relationship, o.checkout = "unknown", "unknown"
		} else {
			if p[o.repo] {
				o.repo = ""
				o.changed = true
			}
			if p[o.worktree] {
				o.worktree, o.name, o.relationship, o.checkout = "", "", "unknown", "unknown"
				o.changed = true
			}
			if o.changed && o.remote == "" && o.resolution != "ambiguous" {
				identity := export.BuildStoredProjectIdentity(export.ProjectIdentityInput{RootPath: o.root, WorktreeRootPath: o.worktree})
				o.key, o.keySource = identity.Key, identity.KeySource
			}
		}
		if o.root == "" {
			k := groupKey{o.project, o.machine, o.remote}
			groups[k] = append(groups[k], o)
		}
	}
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		winner := group[0]
		maxCount, ambiguous := winner.count, winner.resolution == "ambiguous"
		for _, o := range group[1:] {
			if o.count > maxCount {
				maxCount = o.count
			}
			ambiguous = ambiguous || o.resolution == "ambiguous"
			if o.observed > winner.observed || (o.observed == winner.observed && (o.originalRoot < winner.originalRoot || (o.originalRoot == winner.originalRoot && o.id < winner.id))) {
				winner = o
			}
		}
		for _, o := range group {
			o.changed = true
			if o != winner {
				o.deleted = true
			}
		}
		winner.count = maxCount
		if ambiguous {
			winner.resolution = "ambiguous"
		}
	}
	// Delete before updating primary keys so cleared rows can take an empty root.
	for _, o := range all {
		if o.deleted {
			if _, err := tx.ExecContext(ctx, `DELETE FROM project_identity_observations WHERE rowid=?`, o.id); err != nil {
				return err
			}
		}
	}
	for _, o := range all {
		if o.changed && !o.deleted {
			_, err := tx.ExecContext(ctx, `UPDATE project_identity_observations SET root_path=?, repository_path=?, worktree_root_path=?, worktree_name=?, worktree_relationship=?, checkout_state=?, remote_resolution=?, remote_candidate_count=?, key=?, key_source=? WHERE rowid=?`, o.root, o.repo, o.worktree, o.name, o.relationship, o.checkout, o.resolution, o.count, o.key, o.keySource, o.id)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// upgradePathTouches removes path evidence that the archive cannot trust.
func upgradePathTouches(ctx context.Context, tx *sql.Tx, state *pathEvidenceUpgrade) error {
	rows, err := tx.QueryContext(ctx, `SELECT t.id, t.session_id, s.machine, t.repository_touches FROM tool_calls t JOIN sessions s ON s.id=t.session_id WHERE t.repository_touches IS NOT NULL AND t.repository_touches<>''`)
	if err != nil {
		return err
	}
	type change struct {
		id      int64
		session string
		value   any
	}
	var changes []change
	for rows.Next() {
		var id int64
		var session, machine, raw string
		if err := rows.Scan(&id, &session, &machine, &raw); err != nil {
			rows.Close()
			return err
		}
		refs, err := decodeRepositoryTouches(raw)
		if err != nil {
			rows.Close()
			return err
		}
		refs, changed := clearUntrustedTouchPaths(refs, state.untrusted[session], state.contestedKeys[machine])
		if !changed {
			continue
		}
		value, err := encodeRepositoryTouches(ToolCall{RepositoryTouches: refs})
		if err != nil {
			rows.Close()
			return err
		}
		changes = append(changes, change{id, session, value})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	sessions := map[string]bool{}
	for _, c := range changes {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET repository_touches=? WHERE id=?`, c.value, c.id); err != nil {
			return err
		}
		sessions[c.session] = true
	}
	for session := range sessions {
		if err := enqueueArtifactExportTx(contextTransaction{ctx: ctx, tx: tx}, session); err != nil {
			return err
		}
	}
	return nil
}

func clearUntrustedTouchPaths(refs []export.ProjectReference, untrusted bool, contested map[string]bool) ([]export.ProjectReference, bool) {
	changed := false
	kept := refs[:0]
	for _, ref := range refs {
		if ref.Identity == nil {
			kept = append(kept, ref)
			continue
		}
		switch ref.Identity.Kind {
		case export.ProjectKindMachineRoot:
			drop := untrusted || contested[ref.Identity.RootKey] || contested[ref.Identity.RepositoryKey] || contested[ref.Worktree.WorktreeKey] || contested[ref.Worktree.RepositoryKey]
			for _, key := range ref.LocalAncestorRootKeys {
				drop = drop || contested[key]
			}
			if drop {
				changed = true
				continue
			}
		case export.ProjectKindGitRemote:
			if ref.Identity.RootKey != "" && (untrusted || contested[ref.Identity.RootKey]) {
				ref.Identity.RootKey = ""
				changed = true
			}
			if ref.Worktree.WorktreeKey != "" && (untrusted || contested[ref.Worktree.WorktreeKey]) {
				ref.Worktree.WorktreeKey = ""
				changed = true
			}
			var ancestors []string
			for _, key := range ref.LocalAncestorRootKeys {
				if untrusted || contested[key] {
					changed = true
				} else {
					ancestors = append(ancestors, key)
				}
			}
			if changed {
				ref.LocalAncestorRootKeys = ancestors
			}
		}
		kept = append(kept, ref)
	}
	return kept, changed
}
