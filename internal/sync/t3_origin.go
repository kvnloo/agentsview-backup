package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

// t3OriginKey identifies the text a transcript copy carries. A wrapped key
// holds the text T3 stored for a message it delivered behind a sender header.
type t3OriginKey struct {
	text    string
	turn    string
	wrapped bool
}

// t3OriginCount counts the T3 runs that delivered a key's text per origin.
type t3OriginCount struct {
	human, agent uint32
	hasTurn      bool
}

type t3OriginThreadKey struct {
	agent parser.AgentType
	id    string
}

type t3FileStamp struct {
	size  int64
	mtime int64
}

type t3OriginCache struct {
	mu                sync.Mutex
	path              string
	dbStamp, walStamp t3FileStamp
	database          *sql.DB
	threads           map[t3OriginThreadKey][]string
	origins           map[t3OriginThreadKey]map[t3OriginKey]t3OriginCount
	pendingSignatures map[string]string
	unsupported       bool // the database at path was written by a newer or unreadable producer
}

func t3OriginStateKey(agent parser.AgentType, sessionID, path string) string {
	hash := sha256.Sum256([]byte(string(agent) + "\x00" + path + "\x00" + sessionID))
	return "t3_origin:" + hex.EncodeToString(hash[:])
}

func t3OriginSignature(origins map[t3OriginKey]t3OriginCount) string {
	keys := make([]t3OriginKey, 0, len(origins))
	for key := range origins {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].text != keys[j].text {
			return keys[i].text < keys[j].text
		}
		if keys[i].turn != keys[j].turn {
			return keys[i].turn < keys[j].turn
		}
		return !keys[i].wrapped && keys[j].wrapped
	})
	hash := sha256.New()
	for _, key := range keys {
		_, _ = hash.Write([]byte(key.text))
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(key.turn))
		count := origins[key]
		_, _ = fmt.Fprintf(hash, "\x00%t\x00%d\x00%d\x00%t", key.wrapped, count.human, count.agent, count.hasTurn)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func (c *t3OriginCache) stageSignature(key, signature string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingSignatures == nil {
		c.pendingSignatures = make(map[string]string)
	}
	c.pendingSignatures[key] = signature
}

func (c *t3OriginCache) pendingSignature(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	signature, ok := c.pendingSignatures[key]
	return signature, ok
}

func (c *t3OriginCache) clearPendingSignature(key, signature string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingSignatures[key] == signature {
		delete(c.pendingSignatures, key)
	}
}

func t3Stamp(path string) t3FileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return t3FileStamp{}
	}
	return t3FileStamp{info.Size(), info.ModTime().UnixNano()}
}

func t3Command(text string) bool {
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	r, n := utf8.DecodeRuneInString(text)
	if r == '/' {
		return true
	}
	if !unicode.Is(unicode.Sc, r) {
		return false
	}
	for _, c := range text[n:] {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			return true
		}
		if (c < '0' || c > '9') && c != ':' && c != '_' && c != '-' {
			break
		}
	}
	return false
}

// t3LatestMigrationID is the newest T3 Code migration (recorded in
// effect_sql_migrations) whose effect on the projection fields read here was
// checked: migrations 128-133 only add indexes, other tables, or rewrite
// tool-output items. A newer producer may change those fields, so its
// database is not trusted until the pin is advanced after a re-check.
const t3LatestMigrationID = 133

func t3SupportedMigrations(ctx context.Context, database *sql.DB) bool {
	var latest sql.NullInt64
	err := database.QueryRowContext(ctx, `SELECT MAX(migration_id) FROM effect_sql_migrations`).Scan(&latest)
	return err == nil && latest.Valid && latest.Int64 <= t3LatestMigrationID
}

func (c *t3OriginCache) refresh(ctx context.Context, home string) bool {
	if home == "" {
		return false
	}
	path := filepath.Join(config.T3Home(home), "userdata", "statev2.sqlite")
	dbStamp, walStamp := t3Stamp(path), t3Stamp(path+"-wal")
	if dbStamp.mtime == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path == path && c.dbStamp == dbStamp && c.walStamp == walStamp {
		if c.unsupported {
			return false
		}
		if c.database != nil && c.threads != nil {
			return true
		}
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=ro&_busy_timeout=1000"
	database, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return false
	}
	keepDatabase := false
	defer func() {
		if !keepDatabase {
			_ = database.Close()
		}
	}()
	database.SetMaxOpenConns(1)
	if !t3SupportedMigrations(ctx, database) {
		if c.database != nil {
			_ = c.database.Close()
		}
		c.path, c.dbStamp, c.walStamp = path, dbStamp, walStamp
		c.database, c.threads, c.origins, c.unsupported = nil, nil, nil, true
		return false
	}
	rows, err := database.QueryContext(ctx, `SELECT driver, provider_thread_id, json_extract(payload_json, '$.nativeThreadRef.nativeId')
		FROM orchestration_v2_projection_provider_threads
		WHERE driver IN ('codex', 'claudeAgent')`)
	if err != nil {
		return false
	}
	defer rows.Close()
	threads := make(map[t3OriginThreadKey][]string)
	for rows.Next() {
		var provider, providerThreadID string
		var id sql.NullString
		if rows.Scan(&provider, &providerThreadID, &id) != nil {
			return false
		}
		if !id.Valid {
			continue
		}
		agent := parser.AgentCodex
		if provider == "claudeAgent" {
			agent = parser.AgentClaude
		}
		threadKey := t3OriginThreadKey{agent, id.String}
		threads[threadKey] = append(threads[threadKey], providerThreadID)
	}
	if rows.Err() != nil {
		return false
	}
	if c.database != nil {
		_ = c.database.Close()
	}
	c.path, c.dbStamp, c.walStamp = path, dbStamp, walStamp
	c.database, c.threads, c.unsupported = database, threads, false
	c.origins = make(map[t3OriginThreadKey]map[t3OriginKey]t3OriginCount)
	keepDatabase = true
	return true
}

func (c *t3OriginCache) load(ctx context.Context, home string, agent parser.AgentType, nativeID string) map[t3OriginKey]t3OriginCount {
	if !c.refresh(ctx, home) {
		return nil
	}
	threadKey := t3OriginThreadKey{agent, nativeID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if origins, ok := c.origins[threadKey]; ok {
		return origins
	}
	origins := make(map[t3OriginKey]t3OriginCount)
	providerThreadIDs := c.threads[threadKey]
	if len(providerThreadIDs) == 0 {
		return origins
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(providerThreadIDs)), ",")
	args := make([]any, len(providerThreadIDs))
	for i, id := range providerThreadIDs {
		args[i] = id
	}
	// T3 indexes turns by thread and ordinal, so joining them to runs by node
	// rescans the thread's turns per run. Read them once and join here.
	var turns map[[2]string]string
	if agent == parser.AgentCodex {
		turns = c.loadTurns(ctx, placeholders, args)
		if turns == nil {
			return nil
		}
	}
	rows, err := c.database.QueryContext(ctx, `SELECT json_extract(m.payload_json, '$.text'), json_extract(m.payload_json, '$.createdBy'), json_extract(m.payload_json, '$.scheduledTaskId'), r.provider_thread_id, json_extract(r.payload_json, '$.rootNodeId'),
		json_extract(m.payload_json, '$.creationSource'), json_extract(m.payload_json, '$.senderThreadId'), json_type(m.payload_json, '$.linkedSender')
		FROM orchestration_v2_projection_runs r
		JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(r.payload_json, '$.userMessageId')
		WHERE m.role='user' AND r.provider_thread_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var text, sender, scheduled, runThread, rootNode, source, senderThread, linked sql.NullString
		if rows.Scan(&text, &sender, &scheduled, &runThread, &rootNode, &source, &senderThread, &linked) != nil {
			return nil
		}
		if !text.Valid {
			continue
		}
		turn := turns[[2]string{runThread.String, rootNode.String}]
		isScheduled := scheduled.Valid && scheduled.String != ""
		agentSent := sender.String == "agent"
		// T3 stores the text as typed or sent and prepends a sender header
		// only when it hands the message to the provider, so a delivery behind
		// a header is found under the stored text, not the transcript text.
		noted := isScheduled || agentSent && (source.String == "mcp" || senderThread.Valid && senderThread.String != "" || linked.Valid && linked.String == "object")
		wrapped := noted && !t3Command(text.String)
		direct := t3Command(text.String) || parser.IsHarnessSenderHeader(text.String) || parser.IsHarnessReportPrefix(text.String)
		if !wrapped && !direct {
			continue
		}
		add := func(key t3OriginKey) {
			count := origins[key]
			if agentSent || isScheduled {
				count.agent++
			} else {
				count.human++
			}
			origins[key] = count
		}
		for _, wrap := range []bool{false, true} {
			if wrap && !wrapped || !wrap && !direct {
				continue
			}
			key := t3OriginKey{text: text.String, wrapped: wrap}
			add(key)
			if turn != "" {
				count := origins[key]
				count.hasTurn = true
				origins[key] = count
				key.turn = turn
				add(key)
			}
		}
	}
	if rows.Err() != nil {
		return nil
	}
	c.origins[threadKey] = origins
	return origins
}

// loadTurns maps each provider thread and root node to the native turn ID.
func (c *t3OriginCache) loadTurns(ctx context.Context, placeholders string, args []any) map[[2]string]string {
	rows, err := c.database.QueryContext(ctx, `SELECT provider_thread_id, node_id, json_extract(payload_json, '$.nativeTurnRef.nativeId')
		FROM orchestration_v2_projection_provider_turns
		WHERE provider_thread_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	turns := make(map[[2]string]string)
	for rows.Next() {
		var thread, node string
		var id sql.NullString
		if rows.Scan(&thread, &node, &id) != nil {
			return nil
		}
		if id.Valid {
			turns[[2]string{thread, node}] = id.String
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return turns
}

func t3NativeThreadID(agent parser.AgentType, id, path string) string {
	if agent == parser.AgentCodex {
		return parser.CodexThreadIDFromSessionKey(strings.TrimPrefix(id, "codex:"))
	}
	if agent == parser.AgentClaude && path != "" {
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if id == base || strings.HasPrefix(id, base+"-") {
			return base
		}
	}
	return id
}

// markT3Deliveries resolves commands and sender headers against T3 state at
// parse time; later attribution takes effect after a full transcript reparse.
// With useOrigins false (a remote or unverified copy, or no T3 state) the same
// classification runs with no origin evidence, so one transcript counts the
// same wherever it was synced: unclear authorship stays typed.
func (e *Engine) markT3Deliveries(ctx context.Context, agent parser.AgentType, id, path string, messages []parser.ParsedMessage, useOrigins bool) {
	if agent != parser.AgentClaude && agent != parser.AgentCodex {
		return
	}
	var origins map[t3OriginKey]t3OriginCount
	if useOrigins {
		origins = e.t3Origins.load(ctx, e.homeDir, agent, t3NativeThreadID(agent, id, path))
		stateKey := t3OriginStateKey(agent, id, path)
		storedSignature, err := e.db.GetSyncState(ctx, stateKey)
		if err == nil && (len(origins) > 0 || storedSignature != "") {
			e.t3Origins.stageSignature(stateKey, t3OriginSignature(origins))
		}
	}
	classifyT3Deliveries(agent, origins, messages)
}

func classifyT3Deliveries(agent parser.AgentType, origins map[t3OriginKey]t3OriginCount, messages []parser.ParsedMessage) {
	counts := make(map[string]int)
	turnCounts := make(map[t3OriginKey]int)
	for _, m := range messages {
		if t3Candidate(m) {
			counts[m.Content]++
			turnCounts[t3OriginKey{text: m.Content, turn: m.CodexOrigin.TurnID}]++
		}
	}
	for i := range messages {
		m := &messages[i]
		if !t3Candidate(*m) {
			continue
		}
		body, wrapped := parser.HarnessSenderBody(m.Content)
		direct := t3OriginKey{text: m.Content}
		wrap := t3OriginKey{text: body, wrapped: true}
		perTurn := agent == parser.AgentCodex && m.CodexOrigin.TurnID != "" &&
			(origins[direct].hasTurn || wrapped && origins[wrap].hasTurn)
		copies := counts[m.Content]
		if perTurn {
			direct.turn, wrap.turn = m.CodexOrigin.TurnID, m.CodexOrigin.TurnID
			copies = turnCounts[direct]
		}
		human, agentRuns := origins[direct].human, origins[direct].agent
		if wrapped {
			human += origins[wrap].human
			agentRuns += origins[wrap].agent
		}
		// Every source agrees on an agent sender and T3 holds a run for each
		// transcript copy; fewer runs than copies leave a copy unexplained.
		agentOrigin := human == 0 && agentRuns > 0 && int(agentRuns) >= copies
		if m.SourceSubtype == parser.SourceSubtypeHarnessMessage {
			// A person can type or paste a sender header, so it stays a
			// delivery only when T3 identifies this message as agent-sent.
			if !agentOrigin {
				m.SourceSubtype = ""
			}
		} else if agentOrigin {
			m.SourceSubtype = parser.SourceSubtypeHarnessMessage
		}
	}
}

// t3Candidate reports whether T3 origin can decide a message: a typed command,
// or a delivery whose only marker is a sender header, delegated-task report,
// or pull-request notice a person could have typed.
func t3Candidate(m parser.ParsedMessage) bool {
	if m.Role != parser.RoleUser || m.IsSystem {
		return false
	}
	if parser.CountsAsPrompt(m.SourceSubtype) {
		return t3Command(m.Content)
	}
	return m.SourceSubtype == parser.SourceSubtypeHarnessMessage &&
		(parser.IsHarnessSenderHeader(m.Content) || parser.IsHarnessReportPrefix(m.Content))
}

func (e *Engine) t3OriginStateChanged(ctx context.Context, source parser.SourceRef) (bool, error) {
	agent := source.Provider
	if e.idPrefix != "" || e.pathRewriter != nil ||
		(agent != parser.AgentClaude && agent != parser.AgentCodex) {
		return false, nil
	}
	path := source.FingerprintKey
	if path == "" {
		path = providerDiscoveredPath(source)
	}
	if path == "" {
		return false, nil
	}
	var nativeID string
	if agent == parser.AgentCodex {
		nativeID = parser.CodexSessionUUIDFromPath(path)
	} else {
		nativeID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	nativeID = t3NativeThreadID(agent, nativeID, path)
	if nativeID == "" {
		return false, nil
	}
	// A thread T3 no longer lists yields an empty origin set, which differs
	// from a stored signature and restores the message to the typed count. An
	// unreadable T3 database returns nil and leaves stored marks alone.
	origins := e.t3Origins.load(ctx, e.homeDir, agent, nativeID)
	if origins == nil {
		return false, nil
	}
	signature := t3OriginSignature(origins)
	sessionIDs, err := e.db.ListSessionIDsByFilePath(ctx, path, string(agent))
	if err != nil {
		return false, err
	}
	for _, sessionID := range sessionIDs {
		key := t3OriginStateKey(agent, sessionID, path)
		stored, err := e.db.GetSyncState(ctx, key)
		if err != nil {
			return false, err
		}
		if len(origins) == 0 && stored == "" {
			continue
		}
		if stored != signature {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) persistT3OriginSignature(ctx context.Context, agent parser.AgentType, id, path string) {
	key := t3OriginStateKey(agent, id, path)
	signature, ok := e.t3Origins.pendingSignature(key)
	if !ok {
		return
	}
	if err := e.db.SetSyncState(ctx, key, signature); err != nil {
		log.Printf("persist T3 origin signature for %s: %v", id, err)
		return
	}
	e.t3Origins.clearPendingSignature(key, signature)
}

func (c *t3OriginCache) hasThread(ctx context.Context, home string, agent parser.AgentType, id, path string) bool {
	if !c.refresh(ctx, home) {
		return false
	}
	nativeID := t3NativeThreadID(agent, id, path)
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.threads[t3OriginThreadKey{agent, nativeID}]) > 0
}

func (c *t3OriginCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.database != nil {
		_ = c.database.Close()
		c.database = nil
	}
}

// t3AppendNeedsFullParse reports whether an appended command belongs to a
// thread T3 tracks, so earlier copies of its text can be classified again.
func (e *Engine) t3AppendNeedsFullParse(ctx context.Context, agent parser.AgentType, id, path string, messages []parser.ParsedMessage) bool {
	if e.idPrefix != "" || e.pathRewriter != nil || (agent != parser.AgentClaude && agent != parser.AgentCodex) {
		return false
	}
	for _, m := range messages {
		if t3Candidate(m) {
			return e.t3Origins.hasThread(ctx, e.homeDir, agent, id, path)
		}
	}
	return false
}
