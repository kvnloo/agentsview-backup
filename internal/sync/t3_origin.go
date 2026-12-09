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
	mu      sync.Mutex
	path    string
	db, wal t3FileStamp
	origins map[t3OriginKey]uint8
	threads map[t3OriginThreadKey]struct{}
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

func (c *t3OriginCache) load(ctx context.Context, home string) map[t3OriginKey]uint8 {
	if home == "" {
		return nil
	}
	path := filepath.Join(config.T3Home(home), "userdata", "statev2.sqlite")
	dbStamp, walStamp := t3Stamp(path), t3Stamp(path+"-wal")
	if dbStamp.mtime == 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.path == path && c.db == dbStamp && c.wal == walStamp && c.origins != nil {
		return c.origins
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?mode=ro&_busy_timeout=1000"
	database, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil
	}
	defer database.Close()
	rows, err := database.QueryContext(ctx, `SELECT p.provider, json_extract(p.payload_json, '$.nativeThreadRef.nativeId'), json_extract(m.payload_json, '$.text'), json_extract(m.payload_json, '$.createdBy'), json_extract(m.payload_json, '$.scheduledTaskId'), json_extract(t.payload_json, '$.nativeTurnRef.nativeId')
		FROM orchestration_v2_projection_runs r
		JOIN orchestration_v2_projection_provider_threads p ON p.provider_thread_id=r.provider_thread_id
		JOIN orchestration_v2_projection_messages m ON m.message_id=json_extract(r.payload_json, '$.userMessageId')
		LEFT JOIN orchestration_v2_projection_provider_turns t ON t.provider_thread_id=p.provider_thread_id AND t.node_id=json_extract(r.payload_json, '$.rootNodeId')
		WHERE m.role='user' AND p.provider IN ('codex', 'claudeAgent')`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	origins := make(map[t3OriginKey]uint8)
	threads := make(map[t3OriginThreadKey]struct{})
	for rows.Next() {
		var provider string
		var id, text, sender, scheduled, turn sql.NullString
		if rows.Scan(&provider, &id, &text, &sender, &scheduled, &turn) != nil {
			return nil
		}
		if !id.Valid {
			continue
		}
		agent := parser.AgentCodex
		if provider == "claudeAgent" {
			agent = parser.AgentClaude
		}
		threads[t3OriginThreadKey{agent, id.String}] = struct{}{}
		if !text.Valid || !t3Command(text.String) {
			continue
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
	c.path, c.db, c.wal, c.origins, c.threads = path, dbStamp, walStamp, origins, threads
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
		if origins == nil {
			origins = e.t3Origins.load(ctx, e.homeDir)
			if origins == nil {
				return
			}
		}
		nativeID := t3NativeThreadID(agent, id, path)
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
	if c.load(ctx, home) == nil {
		return false
	}
	nativeID := t3NativeThreadID(agent, id, path)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.threads[t3OriginThreadKey{agent, nativeID}]
	return ok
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
