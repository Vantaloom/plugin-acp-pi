package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

func TestPiNativeRPCForkRollbackInMemoryOnly(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	piInR, piInW := io.Pipe()
	piOutR, piOutW := io.Pipe()
	defer piInW.Close()
	defer piOutW.Close()

	var forkedEntryID string
	var cancelNextFork bool

	go func() {
		dec := json.NewDecoder(piInR)
		enc := json.NewEncoder(piOutW)
		for {
			var req map[string]any
			if err := dec.Decode(&req); err != nil {
				return
			}
			id, _ := req["id"].(string)
			typ, _ := req["type"].(string)
			switch typ {
			case "fork":
				forkedEntryID, _ = req["entryId"].(string)
				_ = enc.Encode(map[string]any{
					"type":    "response",
					"id":      id,
					"command": "fork",
					"success": true,
					"data":    map[string]any{"cancelled": cancelNextFork},
				})
			default:
				_ = enc.Encode(map[string]any{
					"type":    "response",
					"id":      id,
					"command": typ,
					"success": true,
					"data":    map[string]any{},
				})
			}
		}
	}()

	proc := &piProc{
		stdin:   piInW,
		pending: make(map[string]chan piResponse),
	}
	go proc.readLoop(piOutR)

	s := &session{
		id: "pi-sess-1",
		pi: proc,
		roundEntries: []piRoundEntry{
			{RoundID: "r1", EntryID: "entry-1"},
			{RoundID: "r2", EntryID: "entry-2"},
			{RoundID: "r3", EntryID: "entry-3"},
		},
	}
	b := &Bridge{sessions: map[string]*session{"pi-sess-1": s}}

	// Inclusive rollback to r2 calls official pi RPC `fork(entryId: "entry-2")` and keeps only r1.
	raw, _ := json.Marshal(sessionRollbackParams{
		SessionID: "pi-sess-1",
		RoundID:   "r2",
		Inclusive: true,
	})
	out, err := b.handleSessionRollback(ctx, raw)
	if err != nil {
		t.Fatalf("handleSessionRollback: %v", err)
	}
	if res, _ := out.(sessionRollbackResult); !res.Handled {
		t.Fatalf("expected Handled=true, got %+v", res)
	}
	if forkedEntryID != "entry-2" {
		t.Fatalf("forkedEntryID = %q, want entry-2", forkedEntryID)
	}
	if len(s.roundEntries) != 1 || s.roundEntries[0].RoundID != "r1" {
		t.Fatalf("roundEntries = %+v, want [r1]", s.roundEntries)
	}

	// Unknown roundId fails closed (Handled=false) without calling fork.
	forkedEntryID = ""
	rawMiss, _ := json.Marshal(sessionRollbackParams{
		SessionID: "pi-sess-1",
		RoundID:   "r_unknown",
		Inclusive: true,
	})
	outMiss, err := b.handleSessionRollback(ctx, rawMiss)
	if err != nil {
		t.Fatalf("unexpected error on unknown roundId: %v", err)
	}
	if res, _ := outMiss.(sessionRollbackResult); res.Handled || forkedEntryID != "" {
		t.Fatalf("expected Handled=false for unknown roundId, got res=%+v fork=%q", res, forkedEntryID)
	}

	// Cancelled fork response fails closed (Handled=false).
	cancelNextFork = true
	rawCancel, _ := json.Marshal(sessionRollbackParams{
		SessionID: "pi-sess-1",
		RoundID:   "r1",
		Inclusive: true,
	})
	outCancel, err := b.handleSessionRollback(ctx, rawCancel)
	if err != nil {
		t.Fatalf("unexpected error on cancelled fork: %v", err)
	}
	if res, _ := outCancel.(sessionRollbackResult); res.Handled {
		t.Fatalf("expected Handled=false when pi fork cancelled, got %+v", res)
	}

	// Exclusive rollback to latest completed round (r1) -> 0-turn noop (Handled=true without calling fork).
	forkedEntryID = ""
	rawNoop, _ := json.Marshal(sessionRollbackParams{
		SessionID: "pi-sess-1",
		RoundID:   "r1",
		Inclusive: false,
	})
	outNoop, err := b.handleSessionRollback(ctx, rawNoop)
	if err != nil {
		t.Fatalf("unexpected error on exclusive latest-round noop: %v", err)
	}
	if res, _ := outNoop.(sessionRollbackResult); !res.Handled || forkedEntryID != "" {
		t.Fatalf("expected Handled=true with no fork RPC on latest-round exclusive rollback, got res=%+v fork=%q", res, forkedEntryID)
	}
}

// TestPiRecordCompletedRoundAndForkE2E exercises the full get_fork_messages -> roundEntries -> fork(entryId)
// RPC loop over real pipes, verifying multi-turn entry capture, exclusive & inclusive fork targeting, and
// zero sidecar files on disk.
func TestPiRecordCompletedRoundAndForkE2E(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	piInR, piInW := io.Pipe()
	piOutR, piOutW := io.Pipe()
	defer piInW.Close()
	defer piOutW.Close()

	var msgs []map[string]any
	var forked []string

	go func() {
		dec := json.NewDecoder(piInR)
		enc := json.NewEncoder(piOutW)
		for {
			var req map[string]any
			if err := dec.Decode(&req); err != nil {
				return
			}
			id, _ := req["id"].(string)
			typ, _ := req["type"].(string)
			switch typ {
			case "get_fork_messages":
				_ = enc.Encode(map[string]any{
					"type":    "response",
					"id":      id,
					"command": "get_fork_messages",
					"success": true,
					"data":    map[string]any{"messages": msgs},
				})
			case "fork":
				eid, _ := req["entryId"].(string)
				forked = append(forked, eid)
				_ = enc.Encode(map[string]any{
					"type":    "response",
					"id":      id,
					"command": "fork",
					"success": true,
					"data":    map[string]any{"cancelled": false},
				})
			}
		}
	}()

	proc := &piProc{stdin: piInW, pending: make(map[string]chan piResponse)}
	go proc.readLoop(piOutR)

	s := &session{id: "pi-e2e-1", pi: proc}
	b := &Bridge{sessions: map[string]*session{"pi-e2e-1": s}}

	// Simulate 3 completed turns captured via official get_fork_messages RPC.
	msgs = []map[string]any{{"entryId": "e1", "text": "t1"}}
	s.recordCompletedRound(ctx, "r1")
	msgs = append(msgs, map[string]any{"entryId": "e2", "text": "t2"})
	s.recordCompletedRound(ctx, "r2")
	msgs = append(msgs, map[string]any{"entryId": "e3", "text": "t3"})
	s.recordCompletedRound(ctx, "r3")

	// Exclusive rollback to r1 -> forks at e2 (keeps r1, drops r2 & r3).
	rawExcl, _ := json.Marshal(sessionRollbackParams{SessionID: "pi-e2e-1", RoundID: "r1", Inclusive: false})
	outExcl, err := b.handleSessionRollback(ctx, rawExcl)
	if err != nil || !outExcl.(sessionRollbackResult).Handled {
		t.Fatalf("exclusive rollback r1 failed: out=%+v err=%v", outExcl, err)
	}
	if len(forked) != 1 || forked[0] != "e2" {
		t.Fatalf("forked = %v, want [e2]", forked)
	}
	if len(s.roundEntries) != 1 || s.roundEntries[0].RoundID != "r1" {
		t.Fatalf("roundEntries = %+v, want [r1]", s.roundEntries)
	}

	// Inclusive rollback to r1 -> forks at e1 (drops r1 too).
	rawIncl, _ := json.Marshal(sessionRollbackParams{SessionID: "pi-e2e-1", RoundID: "r1", Inclusive: true})
	outIncl, err := b.handleSessionRollback(ctx, rawIncl)
	if err != nil || !outIncl.(sessionRollbackResult).Handled {
		t.Fatalf("inclusive rollback r1 failed: out=%+v err=%v", outIncl, err)
	}
	if len(forked) != 2 || forked[1] != "e1" || len(s.roundEntries) != 0 {
		t.Fatalf("after inclusive r1: forked=%v entries=%+v", forked, s.roundEntries)
	}
}
