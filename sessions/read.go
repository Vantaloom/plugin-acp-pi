package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// Session is what a pi session file says about itself.
type Session struct {
	ID      string
	Cwd     string
	Name    string // session_info name ("" = none)
	Title   string // Name, else the first user message (shortened)
	Path    string
	Created time.Time
	Updated time.Time
}

// maxLine bounds one JSONL record (pi writes images inline as base64).
const maxLine = 64 << 20

// readFile parses the header and every entry with an id, in file order.
func readFile(path string) (Session, []entry, error) {
	f, err := os.Open(path)
	if err != nil {
		return Session{}, nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), maxLine)
	var (
		s       = Session{Path: path}
		entries []entry
		first   = true
	)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if first {
			first = false
			var h header
			if err := json.Unmarshal(line, &h); err != nil || h.Type != "session" {
				return Session{}, nil, fmt.Errorf("%s is not a pi session file (no session header)", path)
			}
			if h.Version > FormatVersion {
				return Session{}, nil, fmt.Errorf("%s uses session format %d; this adapter reads up to %d", path, h.Version, FormatVersion)
			}
			s.ID, s.Cwd = h.ID, h.Cwd
			s.Created, _ = time.Parse(time.RFC3339Nano, h.Timestamp)
			continue
		}
		var e entry
		if json.Unmarshal(line, &e) != nil || e.ID == "" {
			continue
		}
		if e.Type == "session_info" {
			s.Name = strings.TrimSpace(e.Name)
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return Session{}, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if first {
		return Session{}, nil, fmt.Errorf("%s is empty", path)
	}
	if st, err := os.Stat(path); err == nil {
		s.Updated = st.ModTime()
	}
	return s, entries, nil
}

// activeBranch is the path from the root to the leaf — the last entry written, which is where pi continues.
func activeBranch(entries []entry) []entry {
	if len(entries) == 0 {
		return nil
	}
	byID := make(map[string]int, len(entries))
	for i, e := range entries {
		byID[e.ID] = i
	}
	var path []entry
	seen := map[string]bool{}
	for i := len(entries) - 1; i >= 0; {
		e := entries[i]
		if seen[e.ID] {
			break
		}
		seen[e.ID] = true
		path = append(path, e)
		if e.ParentID == nil {
			break
		}
		j, ok := byID[*e.ParentID]
		if !ok {
			break
		}
		i = j
	}
	for l, r := 0, len(path)-1; l < r; l, r = l+1, r-1 {
		path[l], path[r] = path[r], path[l]
	}
	return path
}

type rawMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	IsError    bool            `json:"isError"`
	Timestamp  int64           `json:"timestamp"`
	Model      string          `json:"model"`
	// bashExecution (a user's `!command`)
	Command string `json:"command"`
	Output  string `json:"output"`
}

type rawBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// contentBlocks reads message content that is either a string or a block list.
func contentBlocks(raw json.RawMessage) []rawBlock {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return []rawBlock{{Type: "text", Text: s}}
		}
		return nil
	}
	var blocks []rawBlock
	_ = json.Unmarshal(raw, &blocks)
	return blocks
}

// plainText joins the text of the blocks; an image is named, not inlined.
func plainText(blocks []rawBlock) string {
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "image":
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n")
}

// ReadRounds reads a pi session into canonical rounds along its active branch: every user message starts a round;
// replies, thinking and tool calls (with their results and how long they took) follow in order, each with its own time.
// A branch summary, messages an extension added to the conversation and the user's `!` shell commands are notices
// inside the round, since the model saw them; compaction entries are skipped (the full history before them is still in
// the file).
func ReadRounds(path string) (Session, []*acphostv1.CanonicalRound, error) {
	s, entries, err := readFile(path)
	if err != nil {
		return Session{}, nil, err
	}
	var (
		rounds  []*acphostv1.CanonicalRound
		cur     *acphostv1.CanonicalRound
		pending = map[string]*acphostv1.CanonicalTurnItem{}
	)
	startRound := func(ms int64) {
		cur = &acphostv1.CanonicalRound{RoundId: fmt.Sprintf("pi-%s-%d", s.ID, len(rounds)+1), StartedAtUnixMs: ms, EndedAtUnixMs: ms, SourceRuntimeId: "pi"}
		rounds = append(rounds, cur)
	}
	add := func(it *acphostv1.CanonicalTurnItem, ms int64) {
		if cur == nil {
			startRound(ms)
		}
		cur.Items = append(cur.Items, it)
		if ms > cur.EndedAtUnixMs {
			cur.EndedAtUnixMs = ms
		}
	}
	for _, e := range activeBranch(entries) {
		ms := entryMillis(e)
		switch e.Type {
		case "message":
			var m rawMessage
			if json.Unmarshal(e.Message, &m) != nil {
				continue
			}
			if m.Timestamp > 0 {
				ms = m.Timestamp
			}
			switch m.Role {
			case "user":
				text := plainText(contentBlocks(m.Content))
				if strings.TrimSpace(text) == "" {
					continue
				}
				startRound(ms)
				add(&acphostv1.CanonicalTurnItem{Kind: "user", Text: text, AtUnixMs: ms}, ms)
				if s.Title == "" {
					s.Title = shorten(text, 60)
				}
			case "assistant":
				if cur != nil && strings.TrimSpace(m.Model) != "" && cur.SourceModelId == "" {
					cur.SourceModelId = m.Model
				}
				for _, b := range contentBlocks(m.Content) {
					switch b.Type {
					case "thinking":
						if strings.TrimSpace(b.Thinking) != "" {
							add(&acphostv1.CanonicalTurnItem{Kind: "thought", Text: b.Thinking, AtUnixMs: ms}, ms)
						}
					case "text":
						if strings.TrimSpace(b.Text) != "" {
							add(&acphostv1.CanonicalTurnItem{Kind: "assistant", Text: b.Text, AtUnixMs: ms}, ms)
						}
					case "toolCall":
						it := &acphostv1.CanonicalTurnItem{Kind: "tool", CallId: b.ID, ToolName: b.Name, ArgumentsJson: string(bytes.TrimSpace(b.Arguments)), AtUnixMs: ms}
						add(it, ms)
						pending[b.ID] = it
					}
				}
			case "toolResult":
				if it := pending[m.ToolCallID]; it != nil {
					it.OutputText = plainText(contentBlocks(m.Content))
					it.IsError = m.IsError
					if ms > 0 && it.GetAtUnixMs() > 0 && ms >= it.GetAtUnixMs() {
						it.DurationMs = uint64(ms - it.GetAtUnixMs())
					}
					if cur != nil && ms > cur.EndedAtUnixMs {
						cur.EndedAtUnixMs = ms
					}
					delete(pending, m.ToolCallID)
				}
			case "bashExecution":
				add(&acphostv1.CanonicalTurnItem{Kind: "notice", Label: "命令", Text: "Ran `" + m.Command + "`\n```\n" + m.Output + "\n```", AtUnixMs: ms}, ms)
			}
		case "custom_message":
			if e.Display != nil && !*e.Display {
				continue
			}
			if text := plainText(contentBlocks(e.Content)); strings.TrimSpace(text) != "" {
				label := strings.TrimSpace(e.CustomType)
				if label == "" {
					label = "扩展消息"
				}
				add(&acphostv1.CanonicalTurnItem{Kind: "notice", Label: label, Text: text, AtUnixMs: ms}, ms)
			}
		case "branch_summary":
			if strings.TrimSpace(e.Summary) != "" {
				add(&acphostv1.CanonicalTurnItem{Kind: "notice", Label: "分支摘要", Text: e.Summary, AtUnixMs: ms}, ms)
			}
		}
	}
	if s.Name != "" {
		s.Title = shorten(s.Name, 60)
	}
	if len(rounds) == 0 {
		return s, nil, errors.New("the pi session has no messages to import")
	}
	return s, rounds, nil
}

func entryMillis(e entry) int64 {
	if t, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
		return t.UnixMilli()
	}
	return 0
}

func shorten(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}
