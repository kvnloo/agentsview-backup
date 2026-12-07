package parser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
)

var copilotTranscriptBytesRead atomic.Int64

// CopilotTranscriptBytesRead reports transcript payload work for sync scaling checks.
func CopilotTranscriptBytesRead() int64 { return copilotTranscriptBytesRead.Load() }

// Like the OpenCode factory index, this cache is shared by the short-lived
// providers of one engine. It caches producer inputs, never successful archive
// writes: only the engine's persisted fingerprint comparison permits a skip.
type copilotSourceCache struct {
	mu          sync.Mutex
	transcripts map[string]copilotTranscriptFingerprint
	stores      map[string]copilotStoreFingerprint
	// Work counters pin the amount of payload read by scaling regressions.
	transcriptBytes int64
	usageRows       int64
}

const copilotTranscriptFingerprintVersion = 2

type copilotTranscriptFingerprint struct {
	FormatVersion     int `json:"FormatVersion,omitempty"`
	Stat              uint64
	Size, Mtime       int64
	Hash, SessionID   string
	UsesStore         bool
	UnresolvedCallIDs []string `json:"UnresolvedCallIDs,omitempty"`
}

func (f copilotTranscriptFingerprint) encode() (string, error) {
	data, err := json.Marshal(f)
	return base64.RawURLEncoding.EncodeToString(data), err
}

type copilotSpawnEntry struct {
	CallID  string `json:"c"`
	AgentID string `json:"a"`
}

type copilotPersistedOwnership struct {
	Spawns        map[string]string
	HasStoreChild bool
}

func (o copilotPersistedOwnership) empty() bool {
	return len(o.Spawns) == 0 && !o.HasStoreChild
}

func (o copilotPersistedOwnership) clone() copilotPersistedOwnership {
	return copilotPersistedOwnership{
		Spawns:        maps.Clone(o.Spawns),
		HasStoreChild: o.HasStoreChild,
	}
}

func (o copilotPersistedOwnership) equal(other copilotPersistedOwnership) bool {
	return o.HasStoreChild == other.HasStoreChild && maps.Equal(o.Spawns, other.Spawns)
}

type copilotEncodedOwnership struct {
	Spawns        []copilotSpawnEntry `json:"s,omitempty"`
	HasStoreChild bool                `json:"h,omitempty"`
}

func filterCopilotSpawns(spawns map[string]string, allowedCallIDs []string) map[string]string {
	if len(spawns) == 0 || len(allowedCallIDs) == 0 {
		return nil
	}
	var filtered map[string]string
	for _, callID := range allowedCallIDs {
		if agentID := spawns[callID]; agentID != "" {
			if filtered == nil {
				filtered = make(map[string]string)
			}
			filtered[callID] = agentID
		}
	}
	return filtered
}

func encodeCopilotOwnership(ownership copilotPersistedOwnership) (string, error) {
	if ownership.empty() {
		return "", nil
	}
	entries := make([]copilotSpawnEntry, 0, len(ownership.Spawns))
	for callID, agentID := range ownership.Spawns {
		if callID != "" && agentID != "" {
			entries = append(entries, copilotSpawnEntry{CallID: callID, AgentID: agentID})
		}
	}
	hasChild := ownership.HasStoreChild || len(entries) > 0
	if !hasChild {
		return "", nil
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].CallID < entries[j].CallID
	})
	data, err := json.Marshal(copilotEncodedOwnership{
		Spawns:        entries,
		HasStoreChild: hasChild,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func mergeCopilotOwnership(prior, current copilotPersistedOwnership) copilotPersistedOwnership {
	var spawns map[string]string
	if len(prior.Spawns) > 0 || len(current.Spawns) > 0 {
		spawns = make(map[string]string, len(prior.Spawns)+len(current.Spawns))
		for callID, agentID := range prior.Spawns {
			if callID != "" && agentID != "" {
				spawns[callID] = agentID
			}
		}
		for callID, agentID := range current.Spawns {
			if callID != "" && agentID != "" && spawns[callID] == "" {
				spawns[callID] = agentID
			}
		}
		if len(spawns) == 0 {
			spawns = nil
		}
	}
	return copilotPersistedOwnership{
		Spawns:        spawns,
		HasStoreChild: prior.HasStoreChild || current.HasStoreChild || len(spawns) > 0,
	}
}

func restoreCopilotPersistedOwnership(value string) copilotPersistedOwnership {
	rest, ok := strings.CutPrefix(value, "copilot-session:v5:")
	if !ok {
		return copilotPersistedOwnership{}
	}
	parts := strings.SplitN(rest, ":", 3)
	if len(parts) != 3 || parts[1] == "" {
		return copilotPersistedOwnership{}
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return copilotPersistedOwnership{}
	}
	var encoded copilotEncodedOwnership
	if json.Unmarshal(data, &encoded) != nil {
		return copilotPersistedOwnership{}
	}
	var spawns map[string]string
	if len(encoded.Spawns) > 0 {
		spawns = make(map[string]string, len(encoded.Spawns))
		for _, entry := range encoded.Spawns {
			if entry.CallID != "" && entry.AgentID != "" && spawns[entry.CallID] == "" {
				spawns[entry.CallID] = entry.AgentID
			}
		}
		if len(spawns) == 0 {
			spawns = nil
		}
	}
	return copilotPersistedOwnership{
		Spawns:        spawns,
		HasStoreChild: encoded.HasStoreChild || len(spawns) > 0,
	}
}

func mergeCopilotFingerprintOwnership(
	hash string, storeOwnership copilotPersistedOwnership, unresolvedCallIDs []string,
) string {
	if hash == "" || storeOwnership.empty() {
		return hash
	}
	var encodedTranscript, storeHash string
	if rest, ok := strings.CutPrefix(hash, "copilot-session:v4:"); ok {
		parts := strings.SplitN(rest, ":", 2)
		if len(parts) != 2 {
			return hash
		}
		encodedTranscript, storeHash = parts[0], parts[1]
	} else if rest, ok := strings.CutPrefix(hash, "copilot-session:v5:"); ok {
		parts := strings.SplitN(rest, ":", 3)
		if len(parts) != 3 {
			return hash
		}
		encodedTranscript, storeHash = parts[0], parts[2]
	} else {
		return hash
	}
	prior := restoreCopilotPersistedOwnership(hash)
	merged := mergeCopilotOwnership(prior, storeOwnership)
	merged.Spawns = filterCopilotSpawns(merged.Spawns, unresolvedCallIDs)
	if merged.empty() || prior.equal(merged) {
		return hash
	}
	encodedOwnership, err := encodeCopilotOwnership(merged)
	if err != nil {
		return hash
	}
	return fmt.Sprintf("copilot-session:v5:%s:%s:%s", encodedTranscript, encodedOwnership, storeHash)
}

func restoreCopilotTranscriptFingerprint(value string, stat uint64) (copilotTranscriptFingerprint, bool) {
	if stat == 0 {
		return copilotTranscriptFingerprint{}, false
	}
	var encoded string
	if rest, ok := strings.CutPrefix(value, "copilot-session:v4:"); ok {
		parts := strings.SplitN(rest, ":", 2)
		if len(parts) != 2 {
			return copilotTranscriptFingerprint{}, false
		}
		encoded = parts[0]
	} else if rest, ok := strings.CutPrefix(value, "copilot-session:v5:"); ok {
		parts := strings.SplitN(rest, ":", 3)
		if len(parts) != 3 {
			return copilotTranscriptFingerprint{}, false
		}
		encoded = parts[0]
	} else {
		return copilotTranscriptFingerprint{}, false
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return copilotTranscriptFingerprint{}, false
	}
	var f copilotTranscriptFingerprint
	if json.Unmarshal(data, &f) != nil || f.Stat != stat || f.FormatVersion < copilotTranscriptFingerprintVersion {
		return copilotTranscriptFingerprint{}, false
	}
	return f, true
}

type copilotStoreMember struct {
	lastID    int64
	hash      string
	ownership copilotPersistedOwnership
}

type copilotStoreFingerprint struct {
	state   SQLiteContainerState
	members map[string]copilotStoreMember
}

func newCopilotSourceCache() *copilotSourceCache {
	return &copilotSourceCache{
		transcripts: make(map[string]copilotTranscriptFingerprint),
		stores:      make(map[string]copilotStoreFingerprint),
	}
}

func (c *copilotSourceCache) transcript(ctx context.Context, path string, info os.FileInfo, load StoredFingerprintLookup) (copilotTranscriptFingerprint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	workspace := copilotWorkspacePath(path)
	paths := []string{path}
	if workspace != "" {
		paths = append(paths, workspace)
	}
	stat := fileStatTupleDigest(0xC3, paths...)
	if prior, ok := c.transcripts[path]; ok && stat != 0 && prior.Stat == stat {
		return prior, nil
	}
	if load != nil && stat != 0 {
		if value, ok := load(path); ok {
			if prior, valid := restoreCopilotTranscriptFingerprint(value, stat); valid {
				c.transcripts[path] = prior
				return prior, nil
			}
		}
	}
	file, err := os.Open(path)
	if err != nil {
		delete(c.transcripts, path)
		return copilotTranscriptFingerprint{}, err
	}
	defer file.Close()
	c.transcriptBytes += info.Size()
	copilotTranscriptBytesRead.Add(info.Size())
	counted := &countingReader{r: file}
	defer func() { recordContentRead(ctx, counted.n) }()
	h := sha256.New()
	var started time.Time
	sessionID := ""
	var knownCallIDs, referencedCallIDs map[string]bool
	lr := newLineReaderContext(ctx, io.TeeReader(counted, h), maxLineSize)
	defer releaseLineReader(lr)
	for {
		if err := ctx.Err(); err != nil {
			return copilotTranscriptFingerprint{}, err
		}
		line, ok := lr.next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}
		if started.IsZero() {
			ts := parseTimestamp(gjson.Get(line, "timestamp").Str)
			if occurred := parseTimestamp(gjson.Get(line, "occurredAt").Str); !occurred.IsZero() {
				ts = occurred
			}
			started = ts
		}
		typ := gjson.Get(line, "type").Str
		if typ == copilotEventSessionStart {
			if id := gjson.Get(line, "data.sessionId").Str; id != "" {
				sessionID = id
			}
		}
		agentID := gjson.Get(line, "agentId").Str
		if strings.HasPrefix(typ, "subagent.") {
			if callID := gjson.Get(line, "data.toolCallId").Str; callID != "" {
				if agentID != "" {
					if knownCallIDs == nil {
						knownCallIDs = make(map[string]bool)
					}
					knownCallIDs[callID] = true
				} else {
					if referencedCallIDs == nil {
						referencedCallIDs = make(map[string]bool)
					}
					referencedCallIDs[callID] = true
				}
			}
		}
		if parentCallID := gjson.Get(line, "data.parentToolCallId").Str; parentCallID != "" {
			if agentID != "" {
				if knownCallIDs == nil {
					knownCallIDs = make(map[string]bool)
				}
				knownCallIDs[parentCallID] = true
			} else {
				if referencedCallIDs == nil {
					referencedCallIDs = make(map[string]bool)
				}
				referencedCallIDs[parentCallID] = true
			}
		}
	}
	if err := lr.Err(); err != nil {
		return copilotTranscriptFingerprint{}, err
	}
	var unresolvedCallIDs []string
	for callID := range referencedCallIDs {
		if !knownCallIDs[callID] {
			unresolvedCallIDs = append(unresolvedCallIDs, callID)
		}
	}
	sort.Strings(unresolvedCallIDs)
	if sessionID == "" {
		sessionID = sessionIDFromPath(path)
	}
	if workspace != "" {
		data, err := os.ReadFile(workspace)
		if err != nil && !os.IsNotExist(err) {
			return copilotTranscriptFingerprint{}, err
		}
		fmt.Fprintf(h, "\x00workspace:%d\x00", len(data))
		h.Write(data)
	}
	size, mtime := CopilotCompositeFileStat(path, info)
	result := copilotTranscriptFingerprint{
		FormatVersion: copilotTranscriptFingerprintVersion,
		Stat:          stat, Size: size, Mtime: mtime,
		Hash: hex.EncodeToString(h.Sum(nil)), SessionID: sessionID,
		UsesStore:         !started.Before(copilotUsageBasedPricingStartedAt),
		UnresolvedCallIDs: unresolvedCallIDs,
	}
	c.transcripts[path] = result
	return result, nil
}

func (c *copilotSourceCache) usageHash(ctx context.Context, path, sessionID string) (string, copilotPersistedOwnership, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, valid := StatSQLiteContainerState(path)
	if !valid {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			delete(c.stores, path)
			return "", copilotPersistedOwnership{}, nil
		}
	}
	prior, exists := c.stores[path]
	full := !exists ||
		state.DBInode != prior.state.DBInode || state.DBDevice != prior.state.DBDevice
	if valid && exists && state == prior.state && !full {
		member := prior.members[sessionID]
		return member.hash, member.ownership.clone(), nil
	}
	store, err := openSQLiteReadOnly(path, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return "", copilotPersistedOwnership{}, err
	}
	defer store.Close()
	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", copilotPersistedOwnership{}, err
	}
	defer func() { _ = tx.Rollback() }()
	hasUsage, err := copilotStoreHasUsageSchema(ctx, tx.QueryRowContext)
	if err != nil {
		return "", copilotPersistedOwnership{}, fmt.Errorf("checking copilot usage schema: %w", err)
	}
	// Missing or incomplete usage schemas are valid empty results. Cache them
	// with this SQLite state and check again only after the store changes.
	members := make(map[string]copilotStoreMember)
	var ownershipCols string
	if hasUsage {
		ownershipCols, _, err = copilotStoreOwnershipColumns(ctx, tx.QueryRowContext)
	}
	if err == nil && hasUsage && (full || !valid) {
		members, err = c.readUsageHashes(ctx, tx, ownershipCols, "", nil)
	} else if err == nil && hasUsage {
		// sessions is small metadata. The producer's (session_id, id) index makes
		// each MAX lookup bounded; do not aggregate every usage row on a WAL event.
		var rows *sql.Rows
		rows, err = tx.QueryContext(ctx, `SELECT id,
   COALESCE((SELECT MAX(id) FROM assistant_usage_events WHERE session_id = sessions.id), 0)
   FROM sessions`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id string
				var lastID int64
				if err = rows.Scan(&id, &lastID); err != nil {
					break
				}
				if lastID != 0 {
					members[id] = copilotStoreMember{lastID: lastID}
				}
			}
			if err == nil {
				err = rows.Err()
			}
			rows.Close()
		}
		if err == nil {
			for id, member := range members {
				if old, ok := prior.members[id]; ok && old.lastID == member.lastID {
					members[id] = old
					continue
				}
				var changed map[string]copilotStoreMember
				changed, err = c.readUsageHashes(ctx, tx, ownershipCols, "WHERE session_id = ?", []any{id})
				if err != nil {
					break
				}
				members[id] = changed[id]
			}
		}
	}
	if err != nil {
		return "", copilotPersistedOwnership{}, fmt.Errorf("fingerprinting copilot usage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", copilotPersistedOwnership{}, err
	}
	// A failed or unreadable state is never trusted for an idle skip.
	if valid {
		c.stores[path] = copilotStoreFingerprint{state, members}
	}
	member := members[sessionID]
	return member.hash, member.ownership.clone(), nil
}

func (c *copilotSourceCache) readUsageHashes(ctx context.Context, tx *sql.Tx, ownership, where string, args []any) (map[string]copilotStoreMember, error) {
	rows, err := tx.QueryContext(ctx, `SELECT session_id, id, model,
  COALESCE(input_tokens,0), COALESCE(output_tokens,0), COALESCE(cache_read_tokens,0),
  COALESCE(cache_write_tokens,0), COALESCE(reasoning_tokens,0), created_at, `+ownership+`
  FROM assistant_usage_events `+where+` ORDER BY session_id, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]copilotStoreMember)
	var current string
	var h hash.Hash
	var lastID int64
	var memberOwnership copilotPersistedOwnership
	finish := func() {
		if h != nil {
			result[current] = copilotStoreMember{lastID, hex.EncodeToString(h.Sum(nil)), memberOwnership}
		}
	}
	for rows.Next() {
		var id int64
		var sessionID, model, timestamp string
		var agentID, parentToolCallID string
		var input, output, read, write, reasoning int64
		if err := rows.Scan(&sessionID, &id, &model, &input, &output, &read, &write, &reasoning, &timestamp, &agentID, &parentToolCallID); err != nil {
			return nil, err
		}
		c.usageRows++
		if h == nil || sessionID != current {
			finish()
			current = sessionID
			h = sha256.New()
			memberOwnership = copilotPersistedOwnership{}
		}
		lastID = id
		if agentID != "" {
			memberOwnership.HasStoreChild = true
			if parentToolCallID != "" {
				if memberOwnership.Spawns == nil {
					memberOwnership.Spawns = make(map[string]string)
				}
				if memberOwnership.Spawns[parentToolCallID] == "" {
					memberOwnership.Spawns[parentToolCallID] = agentID
				}
			}
		}
		fmt.Fprintf(h, "%d:%q:%d:%d:%d:%d:%d:%q\n", id, model, input, output, read, write, reasoning, timestamp)
		fmt.Fprintf(h, "%q:%q\n", agentID, parentToolCallID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	finish()
	return result, nil
}

// Prune transcript hash entries during authoritative discovery, not on each
// store event. Deleted transcripts must not accumulate in the factory cache.
func (c *copilotSourceCache) pruneTranscripts(root string, seen map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for path := range c.transcripts {
		if copilotRootForEventsPath(path) == filepath.Clean(root) && !seen[path] {
			delete(c.transcripts, path)
		}
	}
}
