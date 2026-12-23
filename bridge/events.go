package bridge

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// The bridge's handling of pi's session events (docs/json.md of pi): each becomes ACP session updates for the host.
// onEvent runs on pi's reader goroutine, so it never calls pi itself.

const (
	// partialEvery bounds how often a running command's output is re-sent to the host.
	partialEvery = 250 * time.Millisecond
	// maxSnapshot bounds the old content kept of a file a write is about to replace (for its diff).
	maxSnapshot = 2 << 20
)

type piUsage struct {
	Input       uint64 `json:"input"`
	Output      uint64 `json:"output"`
	CacheRead   uint64 `json:"cacheRead"`
	CacheWrite  uint64 `json:"cacheWrite"`
	TotalTokens uint64 `json:"totalTokens"`
}

type piContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
}

type piMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Usage        *piUsage        `json:"usage"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
}

type piToolResult struct {
	Content           []piContent     `json:"content"`
	Details           json.RawMessage `json:"details"`
	StructuredContent json.RawMessage `json:"structuredContent"`
}

func (s *session) onEvent(typ string, raw json.RawMessage) {
	switch typ {
	case "message_start":
		s.withTurn(func(t *turn) { t.streamed = map[int]bool{} })
	case "message_update":
		s.onMessageUpdate(raw)
	case "message_end":
		s.onMessageEnd(raw)
	case "tool_execution_start":
		s.onToolStart(raw)
	case "tool_execution_update":
		s.onToolUpdate(raw)
	case "tool_execution_end":
		s.onToolEnd(raw)
	case "compaction_start":
		s.onCompactionStart(raw)
	case "compaction_end":
		s.onCompactionEnd(raw)
	case "auto_retry_start":
		var e struct {
			Attempt      int    `json:"attempt"`
			MaxAttempts  int    `json:"maxAttempts"`
			ErrorMessage string `json:"errorMessage"`
		}
		if json.Unmarshal(raw, &e) == nil {
			s.b.emit(s.id, map[string]any{
				"sessionUpdate": "api_retry",
				"content":       acp.TextBlock(firstNonEmpty(e.ErrorMessage, "retrying the model request")),
				"_meta":         map[string]any{"attempt": e.Attempt, "maxRetries": e.MaxAttempts},
			})
		}
	case "auto_retry_end":
		var e struct {
			Success    bool   `json:"success"`
			FinalError string `json:"finalError"`
		}
		if json.Unmarshal(raw, &e) == nil && !e.Success {
			s.withTurn(func(t *turn) { t.retryFailure = e.FinalError })
		}
	case "agent_settled":
		var e struct {
			Aborted bool `json:"aborted"`
		}
		_ = json.Unmarshal(raw, &e)
		s.settled(e.Aborted)
	case "extension_error":
		var e struct {
			ExtensionPath string `json:"extensionPath"`
			Event         string `json:"event"`
			Error         string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		log.Printf("[acp-pi] pi extension %s failed in %s: %s", filepath.Base(e.ExtensionPath), e.Event, e.Error)
	}
}

func (s *session) withTurn(f func(t *turn)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != nil {
		f(s.turn)
	}
}

func (s *session) onMessageUpdate(raw json.RawMessage) {
	var e struct {
		Event struct {
			Type         string `json:"type"`
			ContentIndex int    `json:"contentIndex"`
			Delta        string `json:"delta"`
		} `json:"assistantMessageEvent"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Event.Delta == "" {
		return
	}
	kind := ""
	switch e.Event.Type {
	case "text_delta":
		kind = "agent_message_chunk"
	case "thinking_delta":
		kind = "agent_thought_chunk"
	default:
		return
	}
	s.withTurn(func(t *turn) { t.streamed[e.Event.ContentIndex] = true })
	s.b.emit(s.id, map[string]any{"sessionUpdate": kind, "content": acp.TextBlock(e.Event.Delta)})
}

// onMessageEnd: an assistant message is complete — text a provider did not stream goes out now, the measured usage is
// the context occupancy, and an error is remembered for the turn's result.
func (s *session) onMessageEnd(raw json.RawMessage) {
	var e struct {
		Message piMessage `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Message.Role != "assistant" {
		return
	}
	var blocks []piContent
	_ = json.Unmarshal(e.Message.Content, &blocks)
	s.mu.Lock()
	t := s.turn
	var streamed map[int]bool
	s.answered = true
	if t != nil {
		streamed = t.streamed
		t.lastStop = e.Message.StopReason
		if e.Message.StopReason == "error" {
			t.lastError = e.Message.ErrorMessage
		}
	}
	s.mu.Unlock()
	for i, b := range blocks {
		if streamed[i] {
			continue
		}
		switch b.Type {
		case "text":
			if b.Text != "" {
				s.b.emit(s.id, map[string]any{"sessionUpdate": "agent_message_chunk", "content": acp.TextBlock(b.Text)})
			}
		case "thinking":
			if b.Thinking != "" {
				s.b.emit(s.id, map[string]any{"sessionUpdate": "agent_thought_chunk", "content": acp.TextBlock(b.Thinking)})
			}
		}
	}
	if u := e.Message.Usage; u != nil {
		used := u.Input + u.CacheRead + u.CacheWrite + u.Output
		if used == 0 {
			used = u.TotalTokens
		}
		if used > 0 {
			s.mu.Lock()
			s.lastUsed = used
			window := s.contextWindow
			s.mu.Unlock()
			upd := map[string]any{"sessionUpdate": "usage_update", "used": used}
			if window > 0 {
				upd["size"] = window
			}
			s.b.emit(s.id, upd)
		}
	}
}

// toolKind is the ACP kind of a pi tool call.
func (s *session) toolKind(name string) string {
	switch name {
	case "read":
		return "read"
	case "grep", "find", "ls":
		return "search"
	case "edit", "write":
		return "edit"
	case "bash", "powershell":
		return "execute"
	}
	if t, ok := s.sessionTools[name]; ok && t.ACPSeatKind != "" {
		return t.ACPSeatKind
	}
	return "other"
}

// toolTitle is the call's one-line caption (the host's assimilation draws the row; this is the agent's own title).
func toolTitle(name string, args map[string]any) string {
	str := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	switch name {
	case "bash", "powershell":
		cmd := str("command")
		if i := strings.IndexByte(cmd, '\n'); i >= 0 {
			cmd = cmd[:i] + " …"
		}
		return firstNonEmpty(shortText(cmd, 160), name)
	case "read", "edit", "write", "ls":
		return firstNonEmpty(str("path"), name)
	case "grep", "find":
		return firstNonEmpty(str("pattern"), name)
	}
	return name
}

func isRemoteMachineURI(p string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(p)), "machine://")
}

func (s *session) absPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if isRemoteMachineURI(p) {
		return p
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(s.cwd, p)
	}
	return filepath.Clean(p)
}

func (s *session) onToolStart(raw json.RawMessage) {
	var e struct {
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Args       json.RawMessage `json:"args"`
	}
	if json.Unmarshal(raw, &e) != nil || e.ToolCallID == "" {
		return
	}
	var args map[string]any
	_ = json.Unmarshal(e.Args, &args)
	run := &toolRun{name: e.ToolName, args: e.Args, started: time.Now()}
	switch e.ToolName {
	case "read", "edit", "write", "ls":
		if p, _ := args["path"].(string); p != "" {
			run.path = s.absPath(p)
		}
	}
	if e.ToolName == "write" && run.path != "" && !isRemoteMachineURI(run.path) {
		// The file as it is before pi replaces it (the tool runs after this event and the permission answer).
		if st, err := os.Stat(run.path); err == nil && !st.IsDir() && st.Size() <= maxSnapshot {
			if b, err := os.ReadFile(run.path); err == nil {
				old := string(b)
				run.oldText = &old
			}
		}
	}
	s.mu.Lock()
	s.tools[e.ToolCallID] = run
	s.mu.Unlock()
	upd := map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    e.ToolCallID,
		"title":         toolTitle(e.ToolName, args),
		"kind":          s.toolKind(e.ToolName),
		"status":        "in_progress",
		"rawInput":      rawOrEmpty(e.Args),
		"_meta":         map[string]any{"toolName": e.ToolName},
	}
	if run.path != "" {
		upd["locations"] = []acp.ToolCallLocation{{Path: run.path}}
	}
	s.b.emit(s.id, upd)
}

func (s *session) onToolUpdate(raw json.RawMessage) {
	var e struct {
		ToolCallID    string       `json:"toolCallId"`
		ToolName      string       `json:"toolName"`
		PartialResult piToolResult `json:"partialResult"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	s.mu.Lock()
	run := s.tools[e.ToolCallID]
	due := run != nil && time.Since(run.lastFlush) >= partialEvery
	if due {
		run.lastFlush = time.Now()
	}
	s.mu.Unlock()
	if !due {
		return
	}
	text := resultText(e.PartialResult.Content)
	if text == "" {
		return
	}
	s.b.emit(s.id, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    e.ToolCallID,
		"status":        "in_progress",
		"content":       []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: text}}},
		"_meta":         map[string]any{"toolName": e.ToolName},
	})
}

func (s *session) onToolEnd(raw json.RawMessage) {
	var e struct {
		ToolCallID string       `json:"toolCallId"`
		ToolName   string       `json:"toolName"`
		Result     piToolResult `json:"result"`
		IsError    bool         `json:"isError"`
		DurationMs uint64       `json:"durationMs"`
	}
	if json.Unmarshal(raw, &e) != nil || e.ToolCallID == "" {
		return
	}
	s.mu.Lock()
	run := s.tools[e.ToolCallID]
	delete(s.tools, e.ToolCallID)
	s.mu.Unlock()
	status := "completed"
	if e.IsError {
		status = "failed"
	}
	text := resultText(e.Result.Content)
	content := []acp.ToolCallContent{{Type: "content", Content: &acp.ContentBlock{Type: "text", Text: text}}}
	meta := map[string]any{"toolName": e.ToolName}
	if e.DurationMs > 0 {
		meta["durationMs"] = e.DurationMs
	}
	if run != nil && !e.IsError {
		switch e.ToolName {
		case "edit":
			var d struct {
				Patch string `json:"patch"`
			}
			if json.Unmarshal(e.Result.Details, &d) == nil && strings.TrimSpace(d.Patch) != "" && run.path != "" {
				content = []acp.ToolCallContent{{Type: "diff", Path: run.path, Patch: &acp.DiffPatchSpec{Format: "git_patch", Text: d.Patch}}}
			}
		case "write":
			var args struct {
				Content string `json:"content"`
			}
			if json.Unmarshal(run.args, &args) == nil && run.path != "" {
				content = []acp.ToolCallContent{{Type: "diff", Path: run.path, OldText: run.oldText, NewText: args.Content}}
			}
		}
	}
	if e.ToolName == "bash" || e.ToolName == "powershell" {
		var sc struct {
			ExitCode *int `json:"exit_code"`
		}
		if json.Unmarshal(e.Result.StructuredContent, &sc) == nil && sc.ExitCode != nil {
			meta["exitCode"] = *sc.ExitCode
		}
	}
	rawOut, _ := json.Marshal(text)
	upd := map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    e.ToolCallID,
		"status":        status,
		"rawOutput":     json.RawMessage(rawOut),
		"content":       content,
		"_meta":         meta,
	}
	if run != nil && run.path != "" {
		upd["locations"] = []acp.ToolCallLocation{{Path: run.path}}
	}
	s.b.emit(s.id, upd)
}

// resultText is a tool result as text: images are named, not inlined (they reach the model, not the flow).
func resultText(content []piContent) string {
	var parts []string
	for _, c := range content {
		switch c.Type {
		case "text":
			parts = append(parts, c.Text)
		case "image":
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n")
}

func rawOrEmpty(raw json.RawMessage) json.RawMessage {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
}

// compactionTrigger names why pi compacted, as the flow's compaction row says it.
func compactionTrigger(reason string) string {
	switch reason {
	case "threshold":
		return "auto"
	case "":
		return "manual"
	default:
		return reason // "manual", "overflow"
	}
}

func (s *session) onCompactionStart(raw json.RawMessage) {
	var e struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &e)
	s.mu.Lock()
	pre := s.lastUsed
	s.mu.Unlock()
	s.b.emit(s.id, map[string]any{
		"sessionUpdate": "context_compaction",
		"title":         "正在压缩上下文…",
		"status":        "in_progress",
		"_meta":         map[string]any{"trigger": compactionTrigger(e.Reason), "preTokens": pre},
	})
}

func (s *session) onCompactionEnd(raw json.RawMessage) {
	var e struct {
		Reason string `json:"reason"`
		Result *struct {
			Summary          string `json:"summary"`
			FirstKeptEntryID string `json:"firstKeptEntryId"`
			TokensBefore     uint64 `json:"tokensBefore"`
		} `json:"result"`
		Aborted      bool   `json:"aborted"`
		ErrorMessage string `json:"errorMessage"`
	}
	_ = json.Unmarshal(raw, &e)
	trigger := compactionTrigger(e.Reason)
	switch {
	case e.Result != nil:
		// The context after it is only pi's estimate until the next response: no post count (the host shows 0).
		summary := e.Result.Summary
		if summary != "" {
			summary += s.keptSteps(e.Result.FirstKeptEntryID)
		}
		s.mu.Lock()
		s.lastUsed, s.compactionSummary = 0, summary
		s.mu.Unlock()
		s.b.emit(s.id, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "上下文已压缩",
			"status":        "completed",
			"_meta":         map[string]any{"trigger": trigger, "preTokens": e.Result.TokensBefore, "summary": summary},
		})
	case e.Aborted:
		s.b.emit(s.id, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "上下文压缩已停止",
			"status":        "failed",
			"_meta":         map[string]any{"trigger": trigger},
		})
	default:
		s.b.emit(s.id, map[string]any{
			"sessionUpdate": "context_compaction",
			"title":         "上下文压缩失败",
			"detail":        e.ErrorMessage,
			"status":        "failed",
			"_meta":         map[string]any{"trigger": trigger},
		})
	}
}
