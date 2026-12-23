package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
)

// entryPi answers the commands a rollback uses, over an in-memory pipe, like pi does: entries in the order they were
// written, and a fork that keeps what stands before the user message.
type entryPi struct {
	entries  []map[string]any
	refuse   bool
	forkedAt string
}

func (f *entryPi) add(role string) {
	f.entries = append(f.entries, map[string]any{"type": "message", "id": fmt.Sprintf("e%d", len(f.entries)+1), "message": map[string]any{"role": role}})
}

func (f *entryPi) index(id string) int {
	for i, e := range f.entries {
		if e["id"] == id {
			return i
		}
	}
	return -1
}

func (f *entryPi) serve(in io.Reader, out io.Writer) {
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	for {
		var req struct{ ID, Type, Since, EntryID string }
		if dec.Decode(&req) != nil {
			return
		}
		res := map[string]any{"type": "response", "id": req.ID, "command": req.Type, "success": true}
		switch req.Type {
		case "get_entries":
			from := f.index(req.Since) + 1
			if req.Since != "" && from == 0 {
				res["success"], res["error"] = false, "Entry not found"
				break
			}
			res["data"] = map[string]any{"entries": f.entries[from:]}
		case "fork":
			f.forkedAt = req.EntryID
			if !f.refuse {
				f.entries = f.entries[:f.index(req.EntryID)]
			}
			res["data"] = map[string]any{"cancelled": f.refuse}
		case "get_state":
			res["data"] = map[string]any{"sessionId": "pi-1", "sessionFile": "session.jsonl"}
		}
		_ = enc.Encode(res)
	}
}

func startEntryPi(t *testing.T) (*entryPi, *session, *Bridge) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = outW.Close() })
	f := &entryPi{}
	go f.serve(inR, outW)
	pi := &piProc{stdin: inW, pending: map[string]chan piResponse{}}
	go pi.readLoop(outR)
	s := &session{id: "s1", pi: pi}
	return f, s, &Bridge{sessions: map[string]*session{"s1": s}}
}

func TestRollbackForksWhereTheRoundBegan(t *testing.T) {
	f, s, b := startEntryPi(t)
	round := func(id string, roles ...string) {
		t.Helper()
		if err := s.beginRound(context.Background(), s.pi, id); err != nil {
			t.Fatal(err)
		}
		for _, r := range roles {
			f.add(r)
		}
	}
	back := func(id string, inclusive bool) bool {
		t.Helper()
		f.forkedAt = ""
		raw, _ := json.Marshal(sessionRollbackParams{SessionID: "s1", RoundID: id, Inclusive: inclusive})
		out, err := b.handleSessionRollback(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		return out.(sessionRollbackResult).Handled
	}
	f.add("system")
	round("r1", "user", "assistant")                      // e2 e3
	round("r2", "user", "assistant", "user", "assistant") // e4..e7: the user spoke into it
	round("r3", "user")                                   // e8: failed before an answer
	round("r4")                                           // never reached pi

	if !back("r4", false) || f.forkedAt != "" {
		t.Fatalf("nothing follows r4, forked at %q", f.forkedAt)
	}
	if !back("r4", true) || f.forkedAt != "" {
		t.Fatalf("r4 left nothing in pi, forked at %q", f.forkedAt)
	}
	if back("r9", true) || f.forkedAt != "" {
		t.Fatal("an unknown round was taken back")
	}
	if !back("r2", false) || f.forkedAt != "e8" {
		t.Fatalf("after r2 comes e8, forked at %q", f.forkedAt)
	}
	f.refuse = true
	if back("r2", true) {
		t.Fatal("a refused fork counts as done")
	}
	f.refuse = false
	if !back("r2", true) || f.forkedAt != "e4" {
		t.Fatalf("r2 begins at e4, forked at %q", f.forkedAt)
	}
	round("r2b", "user", "assistant")
	if !back("r1", true) || f.forkedAt != "e2" {
		t.Fatalf("r1 begins at e2, forked at %q", f.forkedAt)
	}
}
