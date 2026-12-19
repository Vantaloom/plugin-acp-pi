package sessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic session in pi's format 3 (no content from a real session).
var piSample = []string{
	`{"type":"session","version":3,"id":"pi-s1","timestamp":"2026-12-01T10:00:00.000Z","cwd":"/work/pi"}`,
	`{"type":"message","id":"a","parentId":null,"timestamp":"2026-12-01T10:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"tidy the repo"}],"timestamp":1764583201000}}`,
	`{"type":"message","id":"b","parentId":"a","timestamp":"2026-12-01T10:00:02.000Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"t1","name":"bash","arguments":{"command":"ls"}}],"model":"m1","timestamp":1764583202000}}`,
	`{"type":"message","id":"c","parentId":"b","timestamp":"2026-12-01T10:00:04.000Z","message":{"role":"toolResult","toolCallId":"t1","toolName":"bash","content":[{"type":"text","text":"a b"}],"isError":false,"timestamp":1764583204000}}`,
	`{"type":"message","id":"d","parentId":"c","timestamp":"2026-12-01T10:00:05.000Z","message":{"role":"bashExecution","command":"git status","output":"clean","timestamp":1764583205000}}`,
	`{"type":"custom_message","id":"e","parentId":"d","timestamp":"2026-12-01T10:00:06.000Z","customType":"reminder","content":"remember the tests","display":true}`,
	`{"type":"message","id":"f","parentId":"e","timestamp":"2026-12-01T10:00:07.000Z","message":{"role":"assistant","content":[{"type":"text","text":"tidied"}],"model":"m1","timestamp":1764583207000}}`,
	`{"type":"session_info","id":"g","parentId":"f","timestamp":"2026-12-01T10:00:08.000Z","name":"Repo tidy"}`,
}

func TestPeekPrefersTheSessionName(t *testing.T) {
	agent := t.TempDir()
	path := filepath.Join(SessionDirFor(agent, "/work/pi"), "2026-12-01T10-00-00-000Z_pi-s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(piSample, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	notSession := filepath.Join(SessionsDir(agent), "notes.jsonl")
	if err := os.WriteFile(notSession, []byte(`{"hello":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	peek, err := Peek(path)
	if err != nil || peek.Hidden || peek.ID != "pi-s1" || peek.Cwd != "/work/pi" || peek.Title != "Repo tidy" {
		t.Fatalf("peek %+v %v", peek, err)
	}
	other, err := Peek(notSession)
	if err != nil || !other.Hidden {
		t.Fatalf("a file without a session header is hidden: %+v %v", other, err)
	}
}

func TestReadRoundsKeepsTimesAndNotices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(piSample, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, rounds, err := ReadRounds(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Title != "Repo tidy" || len(rounds) != 1 {
		t.Fatalf("title %q rounds %d", s.Title, len(rounds))
	}
	var got []string
	for _, it := range rounds[0].GetItems() {
		got = append(got, it.GetKind()+"/"+it.GetLabel())
		if it.GetAtUnixMs() == 0 {
			t.Fatalf("item without a time: %+v", it)
		}
	}
	if strings.Join(got, ",") != "user/,tool/,notice/命令,notice/reminder,assistant/" {
		t.Fatalf("items %v", got)
	}
	tool := rounds[0].GetItems()[1]
	if tool.GetOutputText() != "a b" || tool.GetDurationMs() != 2000 {
		t.Fatalf("tool %+v", tool)
	}
}
