package sync

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

type t3OriginKey struct {
	agent parser.AgentType
	id    string
	text  string
	turn  string
}

type t3OriginThreadKey struct {
	agent parser.AgentType
	id    string
}

const (
	t3OriginHuman uint8 = 1 << iota
	t3OriginAgent
	t3OriginHasTurn
)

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
	origins           map[t3OriginThreadKey]map[t3OriginKey]uint8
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
	if c.path == path && c.dbStamp == dbStamp && c.walStamp == walStamp && c.database != nil && c.threads != nil {
		return true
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
	rows, err := database.QueryContext(ctx, `SELECT provider, provider_thread_id, json_extract(payload_json, '$.nativeThreadRef.nativeId')
		FROM orchestration_v2_projection_provider_threads
		WHERE provider IN ('codex', 'claudeAgent')`)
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
	c.database, c.threads = database, threads
	c.origins = make(map[t3OriginThreadKey]map[t3OriginKey]uint8)
	keepDatabase = true
	return true
}

func (c *t3OriginCache) load(ctx context.Context, home string, agent parser.AgentType, nativeID string) map[t3OriginKey]uint8 {
	if !c.refresh(ctx, home) {
		return nil
	}
	threadKey := t3OriginThreadKey{agent, nativeID}
	c.mu.Lock()
	defer c.mu.Unlock()
	if origins, ok := c.origins[threadKey]; ok {
		return origins
	}
	origins := make(map[t3OriginKey]uint8)
	providerThreadIDs := c.threads[threadKey]
	if len(providerThreadIDs) == 0 {
		return origins
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(providerThreadIDs)), ",")
	args := make([]any, len(providerThreadIDs))
	for i, id := range providerThreadIDs {
		args[i] = id
	}
	rows, err := c.database.QueryContext(ctx, `SELECT p.provider, json_extract(p.payload_json, '$.nativeThreadRef.nativeId'), json_extract(m.payload_json, '$.text'), json_extract(m.payload_json, '$.createdBy'), json_extract(m.payload_json, '$.scheduledTaskId'), json_extract(t.payload_json, '$.nativeTurnRef.nativeId')
		FROM orchestration_v2_projection_runs r
		JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=r.provider_thread_id
		JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(r.payload_json, '$.userMessageId')
		LEFT JOIN orchestration_v2_projection_provider_turns t ON t.provider_thread_id=p.provider_thread_id AND t.node_id=json_extract(r.payload_json, '$.rootNodeId')
		WHERE m.role='user' AND p.provider_thread_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var provider string
		var id, text, sender, scheduled, turn sql.NullString
		if rows.Scan(&provider, &id, &text, &sender, &scheduled, &turn) != nil {
			return nil
		}
		if !id.Valid || !text.Valid || !t3Command(text.String) {
			continue
		}
		agent := parser.AgentCodex
		if provider == "claudeAgent" {
			agent = parser.AgentClaude
		}
		origin := t3OriginHuman
		if sender.String == "agent" || scheduled.Valid && scheduled.String != "" {
			origin = t3OriginAgent
		}
		key := t3OriginKey{agent, id.String, text.String, ""}
		origins[key] |= origin
		if agent == parser.AgentCodex && turn.Valid && turn.String != "" {
			origins[key] |= t3OriginHasTurn
			key.turn = turn.String
			origins[key] |= origin
		}
	}
	if rows.Err() != nil {
		return nil
	}
	c.origins[threadKey] = origins
	return origins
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

// markT3Deliveries resolves commands against T3 state at parse time; later
// attribution takes effect after a full transcript reparse.
func (e *Engine) markT3Deliveries(ctx context.Context, agent parser.AgentType, id, path string, messages []parser.ParsedMessage) {
	if agent != parser.AgentClaude && agent != parser.AgentCodex {
		return
	}
	var origins map[t3OriginKey]uint8
	counts := make(map[string]int)
	turnCounts := make(map[t3OriginKey]int)
	for _, m := range messages {
		if m.Role == parser.RoleUser && !m.IsSystem && parser.CountsAsPrompt(m.SourceSubtype) && t3Command(m.Content) {
			counts[m.Content]++
			turnCounts[t3OriginKey{agent, "", m.Content, m.CodexOrigin.TurnID}]++
		}
	}
	for i := range messages {
		m := &messages[i]
		if m.Role != parser.RoleUser || m.IsSystem || !parser.CountsAsPrompt(m.SourceSubtype) || !t3Command(m.Content) {
			continue
		}
		nativeID := t3NativeThreadID(agent, id, path)
		if origins == nil {
			origins = e.t3Origins.load(ctx, e.homeDir, agent, nativeID)
			if origins == nil {
				return
			}
		}
		key := t3OriginKey{agent, nativeID, m.Content, ""}
		origin := origins[key]
		unique := counts[m.Content] == 1
		if agent == parser.AgentCodex && m.CodexOrigin.TurnID != "" && origin&t3OriginHasTurn != 0 {
			key.turn = m.CodexOrigin.TurnID
			origin = origins[key]
			unique = turnCounts[t3OriginKey{agent, "", m.Content, key.turn}] == 1
		}
		if unique && origin == t3OriginAgent {
			m.SourceSubtype = parser.SourceSubtypeHarnessMessage
		}
	}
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
		if m.Role == parser.RoleUser && !m.IsSystem && parser.CountsAsPrompt(m.SourceSubtype) && t3Command(m.Content) {
			return e.t3Origins.hasThread(ctx, e.homeDir, agent, id, path)
		}
	}
	return false
}
