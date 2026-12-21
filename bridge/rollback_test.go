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
}
