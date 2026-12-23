package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// L75 danger reflection, pi natively. The host asks (`_vantaloom/danger_reflection/ask`) while a tool call waits for
// its permission answer. The bridge cannot call into the extension, but pi runs an extension command at once even in
// the middle of a run, without adding anything to the session: the bridge sends `/vantaloom-reflect <id>` over RPC
// `prompt`; the command fetches the question ("reflection"), asks the same model once on the transcript pi last sent
// it with the question appended, and hands back the reply ("reflected"). A stop or a timeout sends
// `/vantaloom-reflect-stop <id>`, which aborts that request.

const (
	reflectCommandName     = "vantaloom-reflect"
	reflectStopCommandName = "vantaloom-reflect-stop"
	defaultReflectTimeout  = 90 * time.Second
)

// pendingReflection is the reflection the extension runs for the host right now.
type pendingReflection struct {
	id     string
	params acp.DangerReflectionParams
	done   chan reflectionAnswer
}

// reflectionAnswer is what the extension hands back.
type reflectionAnswer struct {
	ID          string                         `json:"id"`
	Text        string                         `json:"text"`
	ToolCalls   []acp.DangerReflectionToolCall `json:"toolCalls"`
	Usage       *piUsage                       `json:"usage"`
	Error       string                         `json:"error"`
	Unsupported string                         `json:"unsupported"`
}

func (p *pendingReflection) deliver(a reflectionAnswer) {
	select {
	case p.done <- a:
	default:
	}
}

// reflect runs one reflection for the host.
func (s *session) reflect(ctx context.Context, p acp.DangerReflectionParams) acp.DangerReflectionResult {
	s.mu.Lock()
	toolCallID := strings.TrimSpace(p.ToolCallID)
	ready := false
	if toolCallID == "" {
		ready = s.turn == nil && s.completedTurns > 0
	} else {
		ready = s.turn != nil && s.waitingPermission[toolCallID]
	}
	switch {
	case !s.reflectCommand:
		s.mu.Unlock()
		return acp.DangerReflectionResult{Unsupported: "pi 没有加载 Vantaloom 扩展的反思命令"}
	case !ready:
		s.mu.Unlock()
		if toolCallID == "" {
			return acp.DangerReflectionResult{Unsupported: "这个会话此刻没有已完成的一轮可供反思"}
		}
		return acp.DangerReflectionResult{Unsupported: "这条调用此刻没有在等待执行"}
	case s.reflection != nil:
		s.mu.Unlock()
		return acp.DangerReflectionResult{Error: "这个会话里已有一次反思在进行"}
	}
	s.reflectionSeq++
	pr := &pendingReflection{id: fmt.Sprintf("r%d-%d", time.Now().UnixMilli(), s.reflectionSeq), params: p, done: make(chan reflectionAnswer, 1)}
	s.reflection = pr
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.reflection == pr {
			s.reflection = nil
		}
		s.mu.Unlock()
	}()

	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultReflectTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	go func() {
		// pi answers the prompt once the command has finished (its handler awaits the model).
		cctx, done := context.WithTimeout(context.Background(), timeout+30*time.Second)
		defer done()
		raw, err := s.agent().call(cctx, map[string]any{"type": "prompt", "message": "/" + reflectCommandName + " " + pr.id})
		if err != nil {
			pr.deliver(reflectionAnswer{Error: "start the reflection in pi: " + err.Error()})
			return
		}
		var res struct {
			Disposition string `json:"disposition"`
		}
		_ = json.Unmarshal(raw, &res)
		if res.Disposition != "handled" {
			// Cannot happen while the command is registered (hasReflectCommand); say so rather than wait.
			pr.deliver(reflectionAnswer{Error: fmt.Sprintf("pi did not run the reflection command (%q)", res.Disposition)})
		}
	}()

	select {
	case a := <-pr.done:
		return a.result()
	case <-rctx.Done():
		s.stopReflection(pr.id)
		if errors.Is(rctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return acp.DangerReflectionResult{Error: fmt.Sprintf("反思超时（%d 秒）", int(timeout.Seconds()))}
		}
		return acp.DangerReflectionResult{Error: "运行被停止"}
	}
}

// stopReflection aborts the extension's model request for a reflection no one waits for any more.
func (s *session) stopReflection(id string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := s.agent().call(ctx, map[string]any{"type": "prompt", "message": "/" + reflectStopCommandName + " " + id}); err != nil {
			log.Printf("[acp-pi] stop the reflection %s: %v", id, err)
		}
	}()
}

// reflectionQuestion answers the extension's "reflection": the question of the reflection it was started for.
func (s *session) reflectionQuestion(raw json.RawMessage) (any, error) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	s.mu.Lock()
	pr := s.reflection
	s.mu.Unlock()
	if pr == nil || pr.id != strings.TrimSpace(req.ID) {
		return nil, fmt.Errorf("no reflection %q is waiting", req.ID)
	}
	return map[string]any{
		"question":       pr.params.Question,
		"maxOutputBytes": pr.params.MaxOutputBytes,
		"timeoutMs":      pr.params.TimeoutMs,
	}, nil
}

// reflectionAnswered takes the extension's "reflected": the reply of a reflection.
func (s *session) reflectionAnswered(raw json.RawMessage) (any, error) {
	var a reflectionAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	s.mu.Lock()
	pr := s.reflection
	s.mu.Unlock()
	if pr != nil && pr.id == strings.TrimSpace(a.ID) {
		pr.deliver(a)
	}
	return map[string]any{}, nil
}

func (a reflectionAnswer) result() acp.DangerReflectionResult {
	out := acp.DangerReflectionResult{Text: a.Text, ToolCalls: a.ToolCalls, Error: a.Error, Unsupported: a.Unsupported}
	if u := a.Usage; u != nil {
		total := u.TotalTokens
		if total == 0 {
			total = u.Input + u.Output + u.CacheRead + u.CacheWrite
		}
		out.Usage = &acp.TokenUsage{InputTokens: u.Input, OutputTokens: u.Output, CachedReadTokens: u.CacheRead,
			CachedWriteTokens: u.CacheWrite, TotalTokens: total}
	}
	return out
}
