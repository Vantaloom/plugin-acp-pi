package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// turn is one session/prompt: it ends when pi settles (nothing more it will do by itself).
type turn struct {
	done     chan turnOutcome
	once     sync.Once
	started  time.Time
	pi       *piProc // the process it runs in
	stopping bool    // the host asked to stop it

	// What the turn's assistant messages said: the last one's stop reason and error, and the final error of an
	// automatic retry that gave up.
	lastStop     string
	lastError    string
	retryFailure string
	// streamed: the content indices of the message being streamed whose text / thinking already went out as chunks.
	streamed map[int]bool
}

type turnOutcome struct {
	aborted bool
	err     error
}

func (t *turn) finish(o turnOutcome) {
	t.once.Do(func() { t.done <- o })
}

// promptInput is what pi's prompt / steer commands take from ACP content blocks: one text and the images.
func promptInput(blocks []acp.ContentBlock) (string, []map[string]any) {
	var parts []string
	var images []map[string]any
	for _, cb := range blocks {
		switch strings.ToLower(strings.TrimSpace(cb.Type)) {
		case "image":
			if cb.Data != "" {
				data, mime := cb.Data, firstNonEmpty(cb.MimeType, "image/png")
				if rest, ok := strings.CutPrefix(data, "data:"); ok {
					if meta, b64, found := strings.Cut(rest, ","); found {
						data = b64
						if m, _, _ := strings.Cut(meta, ";"); m != "" {
							mime = m
						}
					}
				}
				images = append(images, map[string]any{"type": "image", "data": data, "mimeType": mime})
			}
		case "resource":
			var res struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Blob     string `json:"blob"`
			}
			if len(cb.Resource) > 0 && json.Unmarshal(cb.Resource, &res) == nil {
				if strings.HasPrefix(strings.ToLower(res.MimeType), "image/") && res.Blob != "" {
					images = append(images, map[string]any{"type": "image", "data": res.Blob, "mimeType": res.MimeType})
					continue
				}
				parts = append(parts, fmt.Sprintf("<attached_resource uri=%q mimeType=%q>\n%s\n</attached_resource>", res.URI, res.MimeType, res.Text))
			} else if strings.TrimSpace(cb.Text) != "" {
				parts = append(parts, cb.Text)
			}
		case "resource_link":
			parts = append(parts, fmt.Sprintf("<attached_resource_link uri=%q name=%q mimeType=%q/>", cb.URI, firstNonEmpty(cb.Name, cb.Title), cb.MimeType))
		default:
			if cb.Text != "" {
				parts = append(parts, cb.Text)
			}
		}
	}
	return strings.Join(parts, "\n\n"), images
}

func (s *session) prompt(ctx context.Context, p acp.SessionPromptParams) (any, error) {
	text, images := promptInput(p.Prompt)
	plan := acp.PromptTurnMode(p.Meta) == acp.TurnModePlan
	if plan {
		text = strings.TrimRight(text, "\n") + "\n\n" + acp.PlanTurnDirective
	}
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return acp.SessionPromptResult{StopReason: "end_turn"}, nil
	}
	t := &turn{done: make(chan turnOutcome, 1), started: time.Now(), streamed: map[int]bool{}}
	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		return nil, internalError("a turn is already running in this session")
	}
	s.turn = t
	s.planTurn = plan
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.turn == t {
			s.turn = nil
			s.planTurn = false
			s.completedTurns++
		}
		s.mu.Unlock()
	}()

	pi, err := s.liveAgent(ctx)
	if err != nil {
		return nil, internalError(err.Error())
	}
	s.mu.Lock()
	t.pi = pi
	s.mu.Unlock()
	roundID, _ := p.Meta["roundId"].(string)
	if err := s.beginRound(ctx, pi, strings.TrimSpace(roundID)); err != nil {
		return nil, internalError(err.Error())
	}

	cmd := map[string]any{"type": "prompt", "message": text}
	if len(images) > 0 {
		cmd["images"] = images
	}
	raw, err := pi.call(ctx, cmd)
	if err != nil {
		return nil, internalError(err.Error())
	}
	var res struct {
		Disposition string `json:"disposition"`
	}
	_ = json.Unmarshal(raw, &res)
	if res.Disposition == "handled" {
		// An extension command consumed it: no run started.
		return acp.SessionPromptResult{StopReason: "end_turn"}, nil
	}

	var out turnOutcome
	select {
	case out = <-t.done:
	case <-ctx.Done():
		s.cancel()
		select {
		case out = <-t.done:
		case <-time.After(15 * time.Second):
			return acp.SessionPromptResult{StopReason: "cancelled"}, nil
		}
	}
	switch {
	case out.err != nil:
		return nil, internalError(out.err.Error())
	case out.aborted:
		return acp.SessionPromptResult{StopReason: "cancelled"}, nil
	default:
		return acp.SessionPromptResult{StopReason: "end_turn"}, nil
	}
}

// settled: pi will not continue by itself. The turn's result follows from how its last assistant message ended.
func (s *session) settled(aborted bool) {
	s.mu.Lock()
	t := s.turn
	s.mu.Unlock()
	if t == nil {
		return
	}
	if aborted || t.stopping {
		t.finish(turnOutcome{aborted: true})
		return
	}
	if t.lastStop == "error" {
		msg := firstNonEmpty(t.retryFailure, t.lastError, "the model request failed")
		t.finish(turnOutcome{err: errors.New(msg)})
		return
	}
	t.finish(turnOutcome{})
}

// steer delivers a message into the running turn (pi queues it until the current tool calls finish). The host uses it
// for the note that goes with an approval decision.
func (s *session) steer(ctx context.Context, blocks []acp.ContentBlock) bool {
	s.mu.Lock()
	running := s.turn != nil
	s.mu.Unlock()
	if !running {
		return false
	}
	text, images := promptInput(blocks)
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return false
	}
	cmd := map[string]any{"type": "steer", "message": text}
	if len(images) > 0 {
		cmd["images"] = images
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := s.agent().call(sctx, cmd)
	return err == nil
}

// cancel stops the running turn: queued messages are dropped, pi aborts (it kills the running commands), the
// extension asks still waiting are answered as cancelled, and — on Windows — the commands' processes that lost
// their parent link are ended too.
func (s *session) cancel() {
	s.mu.Lock()
	t := s.turn
	if t != nil && t.stopping {
		// The client's stop notice and its stop request arrive together: the turn is stopped once.
		s.mu.Unlock()
		return
	}
	if t != nil {
		t.stopping = true
	}
	since := time.Time{}
	for _, r := range s.tools {
		if since.IsZero() || r.started.Before(since) {
			since = r.started
		}
	}
	for _, stop := range s.inflight {
		stop()
	}
	s.mu.Unlock()
	if t == nil {
		return
	}
	pi := s.agent()
	go func() {
		ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		if _, err := pi.call(ctx, map[string]any{"type": "clear_queue"}); err != nil {
			log.Printf("[acp-pi] clear the queue before stopping: %v", err)
		}
		if _, err := pi.call(ctx, map[string]any{"type": "abort"}); err != nil {
			log.Printf("[acp-pi] abort: %v", err)
		}
		if !since.IsZero() {
			if n, err := pi.mp.KillStartedSince(since); err != nil {
				log.Printf("[acp-pi] end the stopped commands' processes: %v", err)
			} else if n > 0 {
				log.Printf("[acp-pi] ended %d process(es) the stopped commands left behind", n)
			}
		}
	}()
}

// compact runs pi's compaction. Its progress and result reach the flow through pi's compaction events (events.go).
func (s *session) compact(ctx context.Context, instructions string) (any, error) {
	s.mu.Lock()
	busy := s.turn != nil
	window := s.contextWindow
	s.mu.Unlock()
	if busy {
		return nil, internalError("the session is running a turn; compact after it ends")
	}
	cmd := map[string]any{"type": "compact"}
	if strings.TrimSpace(instructions) != "" {
		cmd["customInstructions"] = instructions
	}
	pi, err := s.liveAgent(ctx)
	if err != nil {
		return nil, internalError(err.Error())
	}
	raw, err := pi.call(ctx, cmd)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			_, _ = pi.call(context.Background(), map[string]any{"type": "abort"})
			return nil, &acp.RPCError{Code: acp.CodeRequestCancelled, Message: "cancelled"}
		}
		return nil, internalError(err.Error())
	}
	var res struct {
		Summary      string `json:"summary"`
		TokensBefore uint64 `json:"tokensBefore"`
	}
	_ = json.Unmarshal(raw, &res)
	s.mu.Lock()
	summary := firstNonEmpty(s.compactionSummary, res.Summary)
	s.mu.Unlock()
	// pi's tokensBefore is its measured context; what follows the compaction is only an estimate until the next
	// model response, so no post count is reported.
	return acp.SessionCompactResult{Compacted: true, PreTokens: res.TokensBefore, ContextWindowTokens: window, SummaryMessage: summary}, nil
}
