package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// Taking rounds back, pi natively: `fork` starts a new branch from right before a user message, with everything
// earlier as it was (compactions, thinking, tool results). Where a round began is noted when it begins, not when it
// ends well: a failed or stopped round is the one most often retried.

const methodSessionRollback = "session/rollback"

// roundStart is where a round begins in pi's session.
type roundStart struct {
	roundID string
	after   string // the newest entry before the round ("": the session was empty)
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

type piEntry struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Message struct {
		Role string `json:"role"`
	} `json:"message"`
}

// entriesAfter lists pi's session entries written after one ("" = all).
func entriesAfter(ctx context.Context, pi *piProc, after string) ([]piEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := map[string]any{"type": "get_entries"}
	if after != "" {
		cmd["since"] = after
	}
	raw, err := pi.call(ctx, cmd)
	if err != nil {
		return nil, err
	}
	var res struct {
		Entries []piEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("read pi's session entries: %w", err)
	}
	return res.Entries, nil
}

// beginRound notes where the round about to be sent begins. A round sent again keeps its first beginning.
func (s *session) beginRound(ctx context.Context, pi *piProc, roundID string) error {
	if roundID == "" {
		return nil
	}
	s.mu.Lock()
	after := s.entryCursor
	s.mu.Unlock()
	entries, err := entriesAfter(ctx, pi, after)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		after = entries[len(entries)-1].ID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entryCursor = after
	if !slices.ContainsFunc(s.rounds, func(r roundStart) bool { return r.roundID == roundID }) {
		s.rounds = append(s.rounds, roundStart{roundID: roundID, after: after})
	}
	return nil
}

func (b *Bridge) handleSessionRollback(ctx context.Context, raw json.RawMessage) (any, error) {
	var p sessionRollbackParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, invalidParams(err)
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "sessionId is required"}
	}
	s := b.lookup(p.SessionID)
	if s == nil {
		return sessionRollbackResult{Handled: false}, nil
	}
	s.mu.Lock()
	busy := s.turn != nil
	s.mu.Unlock()
	if busy {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
	}
	// Not handled: the host starts pi again with the rounds that stay.
	handled, err := s.rollBack(ctx, strings.TrimSpace(p.RoundID), p.Inclusive)
	if err != nil {
		log.Printf("[acp-pi] go back to round %s: %v", p.RoundID, err)
	}
	return sessionRollbackResult{Handled: handled}, nil
}

// rollBack drops the rounds after one (and that one, when inclusive). false: this pi does not know the round.
func (s *session) rollBack(ctx context.Context, roundID string, inclusive bool) (bool, error) {
	pi, err := s.liveAgent(ctx)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	keep := slices.IndexFunc(s.rounds, func(r roundStart) bool { return r.roundID == roundID })
	if keep >= 0 && !inclusive {
		keep++
	}
	if keep < 0 || keep == len(s.rounds) {
		s.mu.Unlock()
		return keep >= 0, nil // past the newest round: nothing to drop
	}
	from := s.rounds[keep]
	s.mu.Unlock()

	entries, err := entriesAfter(ctx, pi, from.after)
	if err != nil {
		return false, err
	}
	first := slices.IndexFunc(entries, func(e piEntry) bool { return e.Type == "message" && e.Message.Role == "user" })
	if first >= 0 {
		fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		raw, err := pi.call(fctx, map[string]any{"type": "fork", "entryId": entries[first].ID})
		if err != nil {
			return false, err
		}
		var res struct {
			Cancelled bool `json:"cancelled"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			return false, fmt.Errorf("read pi's fork answer: %w", err)
		}
		if res.Cancelled {
			return false, fmt.Errorf("an extension refused the fork")
		}
		if _, err := s.readState(ctx); err != nil {
			return false, err
		}
	}
	s.mu.Lock()
	s.rounds, s.entryCursor = s.rounds[:keep], from.after
	s.mu.Unlock()
	return true, nil
}
