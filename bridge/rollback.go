package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

const methodSessionRollback = "session/rollback"

type piRoundEntry struct {
	RoundID string
	EntryID string
}

type sessionRollbackParams struct {
	SessionID       string   `json:"sessionId"`
	RoundID         string   `json:"roundId"`
	Inclusive       bool     `json:"inclusive"`
	RemainingRounds int      `json:"remainingRounds"`
	DroppedTurns    int      `json:"droppedTurns"`
	KeptRoundIDs    []string `json:"keptRoundIds,omitempty"`
}

type sessionRollbackResult struct {
	Handled bool `json:"handled"`
}

// recordCompletedRound queries Pi's official `get_fork_messages` RPC after a clean turn and records the
// latest user message's native `entryId` in memory for exact `session/rollback` targeting.
// Zero sidecar files are written to disk; cold restarts rebuild from `plugins/conversations`.
func (s *session) recordCompletedRound(ctx context.Context, roundID string) {
	roundID = strings.TrimSpace(roundID)
	if roundID == "" || s.pi == nil {
		return
	}
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := s.pi.call(qCtx, map[string]any{"type": "get_fork_messages"})
	if err != nil {
		return
	}
	var payload struct {
		Messages []struct {
			EntryID string `json:"entryId"`
		} `json:"messages"`
	}
	if json.Unmarshal(data, &payload) != nil || len(payload.Messages) == 0 {
		return
	}
	latestEntryID := strings.TrimSpace(payload.Messages[len(payload.Messages)-1].EntryID)
	if latestEntryID == "" {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.roundEntries) - 1; i >= 0; i-- {
		if s.roundEntries[i].RoundID == roundID {
			s.roundEntries[i].EntryID = latestEntryID
			s.roundEntries = s.roundEntries[:i+1]
			return
		}
	}
	s.roundEntries = append(s.roundEntries, piRoundEntry{
		RoundID: roundID,
		EntryID: latestEntryID,
	})
}

func (b *Bridge) handleSessionRollback(ctx context.Context, raw json.RawMessage) (any, error) {
	var p sessionRollbackParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
	}
	sid := strings.TrimSpace(p.SessionID)
	if sid == "" {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
	}
	b.mu.Lock()
	s := b.sessions[sid]
	b.mu.Unlock()
	if s == nil || s.pi == nil {
		return sessionRollbackResult{Handled: false}, nil
	}

	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
	}
	targetEntryID := ""
	newLen := -1
	noop := false
	rid := strings.TrimSpace(p.RoundID)
	if rid != "" {
		for i := len(s.roundEntries) - 1; i >= 0; i-- {
			if s.roundEntries[i].RoundID == rid {
				if p.Inclusive {
					// Pi's official `fork(entryId)` creates a new branch pointing to the parent of `entryId`
					// (dropping `entryId` and all subsequent turns while preserving exact prior entries & thinking).
					targetEntryID = s.roundEntries[i].EntryID
					newLen = i
				} else if i+1 < len(s.roundEntries) {
					targetEntryID = s.roundEntries[i+1].EntryID
					newLen = i + 1
				} else {
					// Exclusive rollback to the latest completed round drops 0 turns — already at exact state.
					noop = true
				}
				break
			}
		}
	}
	s.mu.Unlock()

	if noop {
		return sessionRollbackResult{Handled: true}, nil
	}
	if targetEntryID == "" || newLen < 0 {
		return sessionRollbackResult{Handled: false}, nil
	}

	fCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := s.pi.call(fCtx, map[string]any{"type": "fork", "entryId": targetEntryID})
	if err != nil {
		return sessionRollbackResult{Handled: false}, nil
	}
	var res struct {
		Cancelled bool `json:"cancelled"`
	}
	if len(data) > 0 && json.Unmarshal(data, &res) == nil && res.Cancelled {
		return sessionRollbackResult{Handled: false}, nil
	}

	s.mu.Lock()
	if newLen >= 0 && newLen <= len(s.roundEntries) {
		s.roundEntries = s.roundEntries[:newLen]
	}
	s.mu.Unlock()
	return sessionRollbackResult{Handled: true}, nil
}
