// Package sessions reads and writes pi's session files (JSONL, format version 3: a header line, then entries that form
// a tree through id / parentId). It turns Vantaloom's canonical rounds into a pi session (history relay, rollback,
// export) and a pi session back into canonical rounds (import).
package sessions

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// FormatVersion is the session format pi 1.x writes and reads.
const FormatVersion = 3

type header struct {
	Type          string `json:"type"` // "session"
	Version       int    `json:"version"`
	ID            string `json:"id"`
	Timestamp     string `json:"timestamp"`
	Cwd           string `json:"cwd"`
	ParentSession string `json:"parentSession,omitempty"`
}

// entry is one line after the header. Only the fields of the entry types this package reads or writes are listed;
// the rest of a line is ignored when reading.
type entry struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ParentID  *string         `json:"parentId"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message,omitempty"`
	// compaction / branch_summary
	Summary          string `json:"summary,omitempty"`
	FirstKeptEntryID string `json:"firstKeptEntryId,omitempty"`
	// custom_message
	CustomType string          `json:"customType,omitempty"`
	Content    json.RawMessage `json:"content,omitempty"`
	Display    *bool           `json:"display,omitempty"`
	// session_info
	Name string `json:"name,omitempty"`
}

type textBlock struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

type toolCallBlock struct {
	Type      string          `json:"type"` // "toolCall"
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type usageCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

type usage struct {
	Input       int64     `json:"input"`
	Output      int64     `json:"output"`
	CacheRead   int64     `json:"cacheRead"`
	CacheWrite  int64     `json:"cacheWrite"`
	TotalTokens int64     `json:"totalTokens"`
	Cost        usageCost `json:"cost"`
}

type userMessage struct {
	Role      string `json:"role"` // "user"
	Content   []any  `json:"content"`
	Timestamp int64  `json:"timestamp"`
}

type assistantMessage struct {
	Role       string `json:"role"` // "assistant"
	Content    []any  `json:"content"`
	API        string `json:"api"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Usage      usage  `json:"usage"`
	StopReason string `json:"stopReason"` // "stop" | "toolUse"
	Timestamp  int64  `json:"timestamp"`
}

type toolResultMessage struct {
	Role       string `json:"role"` // "toolResult"
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	Content    []any  `json:"content"`
	IsError    bool   `json:"isError"`
	Timestamp  int64  `json:"timestamp"`
}

// newEntryID is a fresh 8-hex entry id like pi's own.
func newEntryID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// NewSessionID is a fresh random UUID (pi's default session id form).
func NewSessionID() string {
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = 0x40 | (u[6] & 0x0f)
	u[8] = 0x80 | (u[8] & 0x3f)
	h := hex.EncodeToString(u[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func isoTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// DefaultAgentDir is the user's pi config folder (`PI_CODING_AGENT_DIR`, else `~/.pi/agent`).
func DefaultAgentDir() (string, error) {
	if d := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); d != "" {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("find the home folder: %v", err)
	}
	return filepath.Join(home, ".pi", "agent"), nil
}

// SessionDirFor is where pi keeps the sessions of a working folder: `<agent>/sessions/--<cwd>--`, the cwd with its
// leading separator dropped and every `/`, `\` and `:` turned into `-` (pi's getDefaultSessionDirPath).
func SessionDirFor(agentDir, cwd string) string {
	safe := cwd
	if strings.HasPrefix(safe, "/") || strings.HasPrefix(safe, `\`) {
		safe = safe[1:]
	}
	safe = strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(safe)
	return filepath.Join(agentDir, "sessions", "--"+safe+"--")
}

// SessionFileName is pi's file name for a session started at t: `<ISO time with : and . as ->_<id>.jsonl`.
func SessionFileName(t time.Time, id string) string {
	ts := strings.NewReplacer(":", "-", ".", "-").Replace(isoTime(t))
	return ts + "_" + id + ".jsonl"
}

var toolNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// safeToolName keeps a replayed call's name acceptable to every provider (letters, digits, `_`, `-`, at most 64).
func safeToolName(name string) string {
	n := toolNameUnsafe.ReplaceAllString(strings.TrimSpace(name), "_")
	if n == "" {
		n = "tool"
	}
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}
