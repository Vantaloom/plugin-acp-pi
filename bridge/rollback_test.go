package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPiNativeForkRollbackAndPersistence(t *testing.T) {
	rtDir := t.TempDir()
	origFile := filepath.Join(rtDir, "pi-sessions", "orig.jsonl")
	forkFile := filepath.Join(rtDir, "pi-sessions", "forked.jsonl")
	if err := os.MkdirAll(filepath.Dir(origFile), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(origFile, []byte("{\"type\":\"session\"}\n"), 0o600)
	_ = os.WriteFile(forkFile, []byte("{\"type\":\"session\"}\n{\"type\":\"message\"}\n"), 0o600)

	// Fake piProc over in-memory pipes responding to `fork` and `get_state`.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	defer outR.Close()
	defer outW.Close()

	pp := &piProc{
		stdin:   inW,
		stderr:  newTailBuffer(4096),
		pending: map[string]chan piResponse{},
		done:    make(chan struct{}),
	}
	go pp.readLoop(outR)

	var gotForkEntryID string
	go func() {
		sc := bufio.NewScanner(inR)
		enc := json.NewEncoder(outW)
		for sc.Scan() {
			var cmd map[string]any
			if json.Unmarshal(sc.Bytes(), &cmd) != nil {
				continue
			}
			id, _ := cmd["id"].(string)
			typ, _ := cmd["type"].(string)
			switch typ {
			case "fork":
				gotForkEntryID, _ = cmd["entryId"].(string)
				_ = enc.Encode(map[string]any{"type": "response", "id": id, "success": true, "data": map[string]any{"text": "msg2", "cancelled": false}})
			case "get_state":
				_ = enc.Encode(map[string]any{"type": "response", "id": id, "success": true, "data": map[string]any{"sessionId": "pi-s1", "sessionFile": forkFile}})
			}
		}
	}()

	s := &session{
		id:             "pi-s1",
		pi:             pp,
		runtimeDataDir: rtDir,
		sessionFile:    origFile,
		roundEntries: []piRoundEntry{
			{RoundID: "r1", EntryID: "entry-u1"},
			{RoundID: "r2", EntryID: "entry-u2"},
			{RoundID: "r3", EntryID: "entry-u3"},
		},
	}
	b := &Bridge{sessions: map[string]*session{"pi-s1": s}}

	raw, _ := json.Marshal(sessionRollbackParams{
		SessionID:       "pi-s1",
		RoundID:         "r2",
		Inclusive:       true,
		RemainingRounds: 1,
		DroppedTurns:    2,
	})
	out, err := b.handleSessionRollback(context.Background(), raw)
	if err != nil {
		t.Fatalf("handleSessionRollback failed: %v", err)
	}
	res, ok := out.(sessionRollbackResult)
	if !ok || !res.Handled {
		t.Fatalf("expected Handled=true, got %+v", out)
	}
	if gotForkEntryID != "entry-u2" {
		t.Fatalf("pi fork entryId = %q, want entry-u2", gotForkEntryID)
	}
	if len(s.roundEntries) != 1 || s.roundEntries[0].RoundID != "r1" {
		t.Fatalf("remaining roundEntries = %+v, want [r1]", s.roundEntries)
	}

	// Cold restart after native rollback should resume the forked native `.jsonl` directly.
	resumePath, ready := PrepareNativeResume(rtDir)
	if !ready || resumePath != forkFile {
		t.Fatalf("PrepareNativeResume = (%q, %v), want (%q, true)", resumePath, ready, forkFile)
	}
}
