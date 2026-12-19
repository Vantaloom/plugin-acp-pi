package sessions

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// Synthesis is a pi session written from Vantaloom's canonical rounds.
type Synthesis struct {
	ID      string // "" = a fresh one
	Cwd     string
	Name    string // session display name ("" = none)
	Created time.Time
	Rounds  []*acphostv1.CanonicalRound
	// Provider / Model / API name what the replayed assistant messages say produced them (pi requires the fields; the
	// values only label history).
	Provider string
	Model    string
	API      string
}

// Write writes the session as pi's JSONL and returns its id. Rounds become one linear branch: a user item is a user
// message; an agent's reply text and the tool calls that follow it share one assistant message, each call's output a
// tool result after it. Thoughts are left out (another model cannot replay them, and the reply carries what matters).
func (s Synthesis) Write(w io.Writer) (string, error) {
	id := strings.TrimSpace(s.ID)
	if id == "" {
		id = NewSessionID()
	}
	created := s.Created
	if created.IsZero() {
		created = time.Now()
	}
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(header{Type: "session", Version: FormatVersion, ID: id, Timestamp: isoTime(created), Cwd: s.Cwd}); err != nil {
		return "", err
	}
	b := &branchWriter{enc: enc, ids: map[string]bool{}, callIDs: map[string]bool{}, provider: firstNonEmpty(s.Provider, "vantaloom"),
		model: firstNonEmpty(s.Model, "unknown"), api: firstNonEmpty(s.API, "openai-completions"), at: created}
	if name := strings.TrimSpace(s.Name); name != "" {
		if err := b.append(entry{Type: "session_info", Name: name}); err != nil {
			return "", err
		}
	}
	for _, r := range s.Rounds {
		if r.GetStartedAtUnixMs() > 0 {
			b.at = time.UnixMilli(r.GetStartedAtUnixMs())
		}
		if m := strings.TrimSpace(r.GetSourceModelId()); m != "" {
			b.model = m
		}
		for _, it := range r.GetItems() {
			if err := b.item(it); err != nil {
				return "", err
			}
		}
		if err := b.flush(); err != nil {
			return "", err
		}
	}
	if err := bw.Flush(); err != nil {
		return "", err
	}
	return id, nil
}

// WriteFile writes the session to path (the folder is created; an existing file is not overwritten).
func (s Synthesis) WriteFile(path string) (id string, size int64, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", 0, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	id, werr := s.Write(f)
	st, _ := f.Stat()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(path)
		return "", 0, werr
	}
	if st != nil {
		size = st.Size()
	}
	return id, size, nil
}

type branchWriter struct {
	enc      *json.Encoder
	parent   *string
	ids      map[string]bool
	callIDs  map[string]bool
	provider string
	model    string
	api      string
	at       time.Time
	seq      int

	// The assistant message being collected and the tool results that follow it.
	content []any
	calls   int
	results []toolResultMessage
}

func (b *branchWriter) tick() int64 {
	b.seq++
	return b.at.UnixMilli() + int64(b.seq)
}

func (b *branchWriter) append(e entry) error {
	id := newEntryID()
	for b.ids[id] {
		id = newEntryID()
	}
	b.ids[id] = true
	e.ID = id
	e.ParentID = b.parent
	e.Timestamp = isoTime(b.at)
	if err := b.enc.Encode(e); err != nil {
		return err
	}
	b.parent = &id
	return nil
}

func (b *branchWriter) message(m any) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return b.append(entry{Type: "message", Message: raw})
}

func (b *branchWriter) item(it *acphostv1.CanonicalTurnItem) error {
	switch strings.ToLower(strings.TrimSpace(it.GetKind())) {
	case "user":
		if err := b.flush(); err != nil {
			return err
		}
		text := it.GetText()
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return b.message(userMessage{Role: "user", Content: []any{textBlock{Type: "text", Text: text}}, Timestamp: b.tick()})
	case "assistant":
		if strings.TrimSpace(it.GetText()) == "" {
			return nil
		}
		if len(b.results) > 0 { // a reply after tool calls starts the next assistant message
			if err := b.flush(); err != nil {
				return err
			}
		}
		b.content = append(b.content, textBlock{Type: "text", Text: it.GetText()})
		return nil
	case "tool":
		callID := strings.TrimSpace(it.GetCallId())
		if callID == "" || b.callIDs[callID] {
			callID = fmt.Sprintf("call_%d_%d", b.at.UnixMilli(), len(b.callIDs)+1)
		}
		b.callIDs[callID] = true
		name := safeToolName(it.GetToolName())
		b.content = append(b.content, toolCallBlock{Type: "toolCall", ID: callID, Name: name, Arguments: argumentsObject(it.GetArgumentsJson())})
		b.calls++
		out := it.GetOutputText()
		if out == "" {
			out = "(no output)"
		}
		b.results = append(b.results, toolResultMessage{Role: "toolResult", ToolCallID: callID, ToolName: name,
			Content: []any{textBlock{Type: "text", Text: out}}, IsError: it.GetIsError()})
		return nil
	default: // "thought" and anything unknown: not replayed
		return nil
	}
}

// flush writes the collected assistant message and its tool results.
func (b *branchWriter) flush() error {
	if len(b.content) == 0 {
		return nil
	}
	stop := "stop"
	if b.calls > 0 {
		stop = "toolUse"
	}
	if err := b.message(assistantMessage{Role: "assistant", Content: b.content, API: b.api, Provider: b.provider, Model: b.model,
		StopReason: stop, Timestamp: b.tick()}); err != nil {
		return err
	}
	for _, r := range b.results {
		r.Timestamp = b.tick()
		if err := b.message(r); err != nil {
			return err
		}
	}
	b.content, b.calls, b.results = nil, 0, nil
	return nil
}

// argumentsObject is a tool call's arguments as the JSON object pi's ToolCall requires: a call recorded with
// non-object arguments keeps them under "input".
func argumentsObject(raw string) json.RawMessage {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &obj) == nil && obj != nil {
			return json.RawMessage(raw)
		}
		wrapped, _ := json.Marshal(map[string]string{"input": raw})
		return wrapped
	}
	return json.RawMessage(`{}`)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
