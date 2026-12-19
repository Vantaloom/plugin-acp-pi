package sessions

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

func sampleRounds() []*acphostv1.CanonicalRound {
	return []*acphostv1.CanonicalRound{
		{RoundId: "r1", StartedAtUnixMs: 1_800_000_000_000, SourceModelId: "ch1::m", Items: []*acphostv1.CanonicalTurnItem{
			{Kind: "user", Text: "list the files"},
			{Kind: "thought", Text: "I should run ls"},
			{Kind: "assistant", Text: "Listing."},
			{Kind: "tool", CallId: "c1", ToolName: "bash", ArgumentsJson: `{"command":"ls"}`, OutputText: "a.txt\nb.txt"},
			{Kind: "tool", CallId: "c2", ToolName: "mcp__vantaloom__vantaloom_read_file", ArgumentsJson: `{"path":"a.txt"}`, OutputText: "hello", IsError: false},
			{Kind: "assistant", Text: "Two files."},
		}},
		{RoundId: "r2", StartedAtUnixMs: 1_800_000_100_000, Items: []*acphostv1.CanonicalTurnItem{
			{Kind: "user", Text: "run the weird tool"},
			{Kind: "tool", CallId: "c1", ToolName: "Weird Tool!", ArgumentsJson: `not json`, OutputText: "", IsError: true},
			{Kind: "assistant", Text: "It failed."},
		}},
	}
}

func TestSynthesizedSessionIsWellFormed(t *testing.T) {
	var buf bytes.Buffer
	id, err := Synthesis{Cwd: "/work", Name: "relay", Rounds: sampleRounds(), Created: time.UnixMilli(1_800_000_000_000)}.Write(&buf)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	var h header
	if err := json.Unmarshal([]byte(lines[0]), &h); err != nil || h.Type != "session" || h.Version != 3 || h.ID != id || h.Cwd != "/work" {
		t.Fatalf("header %q: %+v %v", lines[0], h, err)
	}
	var roles []string
	var prev *string
	callIDs := map[string]bool{}
	for _, l := range lines[1:] {
		var e entry
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("entry %q: %v", l, err)
		}
		if (prev == nil) != (e.ParentID == nil) || (prev != nil && *prev != *e.ParentID) {
			t.Fatalf("entry %s does not continue the branch (parent %v, want %v)", e.ID, e.ParentID, prev)
		}
		id := e.ID
		prev = &id
		if e.Type != "message" {
			roles = append(roles, e.Type)
			continue
		}
		var m struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
			Stop    string            `json:"stopReason"`
		}
		_ = json.Unmarshal(e.Message, &m)
		roles = append(roles, m.Role+":"+m.Stop)
		for _, c := range m.Content {
			var tc toolCallBlock
			if json.Unmarshal(c, &tc) == nil && tc.Type == "toolCall" {
				if callIDs[tc.ID] {
					t.Fatalf("duplicate call id %s", tc.ID)
				}
				callIDs[tc.ID] = true
				var args map[string]any
				if json.Unmarshal(tc.Arguments, &args) != nil {
					t.Fatalf("arguments of %s are not an object: %s", tc.Name, tc.Arguments)
				}
				if strings.ContainsAny(tc.Name, " !") {
					t.Fatalf("unsafe tool name %q", tc.Name)
				}
			}
		}
	}
	want := []string{"session_info", "user:", "assistant:toolUse", "toolResult:", "toolResult:", "assistant:stop",
		"user:", "assistant:toolUse", "toolResult:", "assistant:stop"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Fatalf("branch\n got %v\nwant %v", roles, want)
	}
}

func TestRoundTripThroughFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	id, size, err := Synthesis{Cwd: dir, Rounds: sampleRounds()}.WriteFile(path)
	if err != nil || size == 0 {
		t.Fatalf("write: %v (%d bytes)", err, size)
	}
	if _, _, err := (Synthesis{Cwd: dir}).WriteFile(path); err == nil {
		t.Fatal("an existing session file was overwritten")
	}
	s, rounds, err := ReadRounds(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != id || s.Cwd != dir || s.Title != "list the files" {
		t.Fatalf("session %+v", s)
	}
	if len(rounds) != 2 {
		t.Fatalf("rounds: %d", len(rounds))
	}
	var got []string
	for _, it := range rounds[0].GetItems() {
		got = append(got, it.GetKind()+":"+it.GetText()+it.GetOutputText())
	}
	want := []string{"user:list the files", "assistant:Listing.", "tool:a.txt\nb.txt", "tool:hello", "assistant:Two files."}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("round 1\n got %q\nwant %q", got, want)
	}
	tool := rounds[1].GetItems()[1]
	if !tool.GetIsError() || tool.GetToolName() != "Weird_Tool_" || !strings.Contains(tool.GetArgumentsJson(), `"input"`) {
		t.Fatalf("round 2 tool %+v", tool)
	}
}

// pi keeps the line it continues from as the last entry: an abandoned branch is not imported.
func TestReadFollowsTheActiveBranch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.jsonl")
	lines := []string{
		`{"type":"session","version":3,"id":"s1","timestamp":"2026-12-16T00:00:00.000Z","cwd":"/w"}`,
		`{"type":"message","id":"a","parentId":null,"timestamp":"2026-12-16T00:00:01.000Z","message":{"role":"user","content":"first","timestamp":1}}`,
		`{"type":"message","id":"b","parentId":"a","timestamp":"2026-12-16T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"abandoned"}],"timestamp":2}}`,
		`{"type":"branch_summary","id":"c","parentId":"a","timestamp":"2026-12-16T00:00:03.000Z","fromId":"b","summary":"tried X"}`,
		`{"type":"message","id":"d","parentId":"c","timestamp":"2026-12-16T00:00:04.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"kept"}],"timestamp":4}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, rounds, err := ReadRounds(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range rounds[0].GetItems() {
		got = append(got, it.GetKind()+":"+it.GetText())
	}
	want := []string{"user:first", "notice:tried X", "thought:hm", "assistant:kept"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

func TestSessionDirMatchesPi(t *testing.T) {
	for cwd, want := range map[string]string{
		"/home/u/proj":     "--home-u-proj--",
		`D:\Projects\demo`: "--D--Projects-demo--",
		`\\server\share`:   "---server-share--",
	} {
		if got := filepath.Base(SessionDirFor("/a", cwd)); got != want {
			t.Fatalf("%s: got %s want %s", cwd, got, want)
		}
	}
	if got := SessionFileName(time.Date(2026, 12, 16, 2, 39, 3, 486_000_000, time.UTC), "x"); got != "2026-12-16T02-39-03-486Z_x.jsonl" {
		t.Fatalf("file name %s", got)
	}
}

func TestListAndFind(t *testing.T) {
	agent := t.TempDir()
	cwd := "/w/p"
	s := Synthesis{Cwd: cwd, Rounds: sampleRounds(), Created: time.Now()}
	id := NewSessionID()
	path := ExportPath(agent, cwd, s, id)
	s.ID = id
	if _, _, err := s.WriteFile(path); err != nil {
		t.Fatal(err)
	}
	files, err := SessionFiles(SessionsDir(agent))
	if err != nil || len(files) != 1 || files[0].Path != path {
		t.Fatalf("files %+v %v", files, err)
	}
	peek, err := Peek(path)
	if err != nil || peek.Hidden || peek.ID != id || peek.Title != "list the files" || peek.Cwd != cwd {
		t.Fatalf("peek %+v %v", peek, err)
	}
	if got, err := FindByID(agent, id); err != nil || got != path {
		t.Fatalf("find: %s %v", got, err)
	}
	if _, err := FindByID(agent, "missing"); err == nil {
		t.Fatal("found a missing session")
	}
}
