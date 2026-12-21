package bridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

const (
	methodSessionRollback  = "session/rollback"
	piNativeStateFileName  = "pi-native-state.json"
	rollbackCutoffFileName = "rollback-cutoff.json"
)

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

type piRoundEntry struct {
	RoundID string `json:"roundId"`
	EntryID string `json:"entryId"`
}

type piNativeState struct {
	SessionFile string         `json:"sessionFile,omitempty"`
	Rounds      []piRoundEntry `json:"rounds,omitempty"`
	UpdatedAtMs int64          `json:"updatedAtMs"`
}

func loadPiNativeState(rtDir string) (*piNativeState, error) {
	if strings.TrimSpace(rtDir) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(rtDir, piNativeStateFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st piNativeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func savePiNativeState(rtDir string, st *piNativeState) error {
	if strings.TrimSpace(rtDir) == "" || st == nil {
		return nil
	}
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		return err
	}
	st.UpdatedAtMs = time.Now().UnixMilli()
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	path := filepath.Join(rtDir, piNativeStateFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PrepareNativeResume checks whether a live Pi native `.jsonl` session file can be resumed directly on cold start
// (preserving native thinking blocks, signatures, and images). If a cold rollback cutoff is pending, it clears the
// stale native pointer so the host's truncated history rebuilds cleanly.
func PrepareNativeResume(rtDir string) (sessionFile string, nativeReady bool) {
	rtDir = strings.TrimSpace(rtDir)
	if rtDir == "" {
		return "", false
	}
	cutoffPath := filepath.Join(rtDir, rollbackCutoffFileName)
	if _, err := os.Stat(cutoffPath); err == nil {
		_ = os.Remove(cutoffPath)
		_ = os.Remove(filepath.Join(rtDir, piNativeStateFileName))
		return "", false
	}
	st, err := loadPiNativeState(rtDir)
	if err != nil || st == nil || strings.TrimSpace(st.SessionFile) == "" {
		return "", false
	}
	if info, err := os.Stat(st.SessionFile); err == nil && !info.IsDir() && info.Size() > 0 {
		return st.SessionFile, true
	}
	return "", false
}

type piForkMessage struct {
	EntryID string `json:"entryId"`
	Text    string `json:"text"`
}

func (s *session) fetchForkMessages(ctx context.Context) ([]piForkMessage, error) {
	if s.pi == nil {
		return nil, nil
	}
	fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := s.pi.call(fCtx, map[string]any{"type": "get_fork_messages"})
	if err != nil {
		return nil, err
	}
	var res struct {
		Messages []piForkMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	return res.Messages, nil
}

func (s *session) recordCompletedRound(ctx context.Context, roundID string) {
	roundID = strings.TrimSpace(roundID)
	msgs, err := s.fetchForkMessages(ctx)
	if err != nil || len(msgs) == 0 {
		return
	}
	lastEntryID := strings.TrimSpace(msgs[len(msgs)-1].EntryID)
	if lastEntryID == "" {
		return
	}

	s.mu.Lock()
	if roundID != "" {
		replaced := false
		for i := len(s.roundEntries) - 1; i >= 0; i-- {
			if s.roundEntries[i].RoundID == roundID {
				s.roundEntries[i].EntryID = lastEntryID
				s.roundEntries = s.roundEntries[:i+1]
				replaced = true
				break
			}
		}
		if !replaced {
			s.roundEntries = append(s.roundEntries, piRoundEntry{
				RoundID: roundID,
				EntryID: lastEntryID,
			})
		}
	}
	rtDir := s.runtimeDataDir
	sessFile := s.sessionFile
	roundsCopy := append([]piRoundEntry(nil), s.roundEntries...)
	s.mu.Unlock()

	if rtDir != "" && sessFile != "" {
		_ = savePiNativeState(rtDir, &piNativeState{
			SessionFile: sessFile,
			Rounds:      roundsCopy,
		})
	}
}

func (b *Bridge) handleSessionRollback(ctx context.Context, raw json.RawMessage) (any, error) {
	var p sessionRollbackParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, invalidParams(err)
	}
	s := b.lookup(p.SessionID)
	if s == nil || s.pi == nil {
		return sessionRollbackResult{Handled: false}, nil
	}

	s.mu.Lock()
	if s.turn != nil {
		s.mu.Unlock()
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "cannot rollback while turn is active"}
	}
	entries := append([]piRoundEntry(nil), s.roundEntries...)
	rtDir := s.runtimeDataDir
	s.mu.Unlock()

	targetEntryID := ""
	newLen := -1
	rid := strings.TrimSpace(p.RoundID)
	if rid != "" {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].RoundID == rid {
				if p.Inclusive {
					targetEntryID = entries[i].EntryID
					newLen = i
				} else if i+1 < len(entries) {
					targetEntryID = entries[i+1].EntryID
					newLen = i + 1
				}
				break
			}
		}
	}

	// Fallback: query Pi's live `get_fork_messages` and select by `remainingRounds` index.
	if targetEntryID == "" {
		if msgs, err := s.fetchForkMessages(ctx); err == nil && p.RemainingRounds >= 0 && p.RemainingRounds < len(msgs) {
			targetEntryID = strings.TrimSpace(msgs[p.RemainingRounds].EntryID)
			if p.RemainingRounds <= len(entries) {
				newLen = p.RemainingRounds
			}
		}
	}
	if targetEntryID == "" {
		return sessionRollbackResult{Handled: false}, nil
	}

	// Official Pi RPC command: `fork` rewinds the live session cleanly to the exact state before `entryId`,
	// preserving every prior message, thinking block, signature, image, and tool call without killing Pi.
	if _, err := s.pi.call(ctx, map[string]any{
		"type":    "fork",
		"entryId": targetEntryID,
	}); err != nil {
		return sessionRollbackResult{Handled: false}, nil
	}

	newSessionFile := ""
	if stRaw, err := s.pi.call(ctx, map[string]any{"type": "get_state"}); err == nil {
		var st struct {
			SessionFile string `json:"sessionFile"`
		}
		if json.Unmarshal(stRaw, &st) == nil {
			newSessionFile = strings.TrimSpace(st.SessionFile)
		}
	}

	s.mu.Lock()
	if newLen >= 0 && newLen <= len(s.roundEntries) {
		s.roundEntries = s.roundEntries[:newLen]
	}
	if newSessionFile != "" {
		s.sessionFile = newSessionFile
	}
	sessFile := s.sessionFile
	roundsCopy := append([]piRoundEntry(nil), s.roundEntries...)
	s.mu.Unlock()

	if rtDir != "" && sessFile != "" {
		_ = savePiNativeState(rtDir, &piNativeState{
			SessionFile: sessFile,
			Rounds:      roundsCopy,
		})
	}
	return sessionRollbackResult{Handled: true}, nil
}
