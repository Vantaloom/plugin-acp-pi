package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"vantaloom.dev/plugins/acp-pi/sessions"
)

// The pi process behind a session. It can die under us (a crash, a kill, out of memory); pi keeps the conversation in
// its session file, so the next thing asked of it starts pi again on that file, with its compactions as they were.

// piState is what pi says it runs with.
type piState struct {
	SessionID     string `json:"sessionId"`
	SessionFile   string `json:"sessionFile"`
	ThinkingLevel string `json:"thinkingLevel"`
	Model         *struct {
		ID            string `json:"id"`
		ContextWindow uint64 `json:"contextWindow"`
	} `json:"model"`
}

// agent is the pi process the session runs on right now.
func (s *session) agent() *piProc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pi
}

// startAgent starts pi, on a session file when one is given.
func (s *session) startAgent(ctx context.Context, sessionFile string) (piState, error) {
	spec := s.launch
	if sessionFile != "" {
		spec.Args = append(slices.Clone(spec.Args), "--session", sessionFile)
	}
	pi, err := startPi(context.Background(), spec, s.onEvent, s.onUIRequest)
	if err != nil {
		return piState{}, err
	}
	s.mu.Lock()
	s.pi = pi
	s.mu.Unlock()
	go func() {
		<-pi.done
		s.onExit(pi)
	}()
	state, err := s.readState(ctx)
	if err != nil {
		pi.stop(stopGrace)
	}
	return state, err
}

// readState asks pi what it runs with and remembers its session file, which a fork replaces.
func (s *session) readState(ctx context.Context) (piState, error) {
	raw, err := s.agent().call(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return piState{}, err
	}
	var state piState
	if err := json.Unmarshal(raw, &state); err != nil || strings.TrimSpace(state.SessionID) == "" {
		return piState{}, fmt.Errorf("pi get_state gave no session id: %s", shortText(string(raw), 300))
	}
	s.mu.Lock()
	s.sessionFile = state.SessionFile
	s.mu.Unlock()
	return state, nil
}

// liveAgent is the running pi, started again on its session when it died.
func (s *session) liveAgent(ctx context.Context) (*piProc, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.Lock()
	pi, closed, answered := s.pi, s.closed, s.answered
	file, model, effort := s.sessionFile, s.modelID, s.effort
	s.mu.Unlock()
	if !pi.hasExited() {
		return pi, nil
	}
	if closed {
		return nil, errors.New("this pi session is closed")
	}
	if _, err := os.Stat(file); err != nil {
		if answered || !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s；它的会话文件读不到了，之前的对话接不上：%w", pi.exitReason(), err)
		}
		// pi writes the file with its first answer: before that there is nothing to go on from.
		file = ""
		s.mu.Lock()
		s.rounds, s.entryCursor = nil, ""
		s.mu.Unlock()
	}
	log.Printf("[acp-pi] %s; starting it again on %s", pi.exitReason(), firstNonEmpty(filepath.Base(file), "a fresh session"))
	state, err := s.startAgent(ctx, file)
	if err != nil {
		return nil, fmt.Errorf("start pi again: %w", err)
	}
	pi = s.agent()
	if model != "" && (state.Model == nil || state.Model.ID != model) {
		if err := s.applyModel(ctx, pi, model); err != nil {
			return nil, err
		}
	}
	if effort != "" && state.ThinkingLevel != effort {
		if _, err := pi.call(ctx, map[string]any{"type": "set_thinking_level", "level": effort}); err != nil {
			return nil, err
		}
	}
	return pi, nil
}

// onExit: a pi is gone. The turn waiting on it fails with why, and what it was running or asking is over.
func (s *session) onExit(pi *piProc) {
	s.mu.Lock()
	if s.pi != pi {
		s.mu.Unlock()
		return
	}
	t := s.turn
	if t != nil && t.pi != pi {
		t = nil
	}
	s.tools = map[string]*toolRun{}
	for _, stop := range s.inflight {
		stop()
	}
	s.mu.Unlock()
	if t != nil {
		t.finish(turnOutcome{err: errors.New(pi.exitReason())})
	}
}

// keptSteps names what pi keeps word for word behind the summary it just wrote; the summary was made without it.
func (s *session) keptSteps(firstKept string) string {
	s.mu.Lock()
	file := s.sessionFile
	s.mu.Unlock()
	if firstKept == "" {
		return ""
	}
	steps, err := sessions.StepsFrom(file, firstKept)
	if err != nil {
		log.Printf("[acp-pi] read what pi keeps after its compaction: %v", err)
		return ""
	}
	if len(steps) == 0 {
		return ""
	}
	return "\n\nWhat happened after the part this summary covers:\n- " + strings.Join(steps, "\n- ")
}
