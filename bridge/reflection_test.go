package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// fakeReflectPi stands in for `pi --mode rpc` with the bridge extension loaded: "/vantaloom-reflect <id>" runs the
// extension's command (fetch the question over the dialog channel, answer with the scripted reply); every command it
// got is recorded.
type fakeReflectPi struct {
	mu       sync.Mutex
	commands []string
	question string
	// answer: what the extension's model call produced; nil = never answers (a hung model request).
	answer map[string]any
	// promptBlocks: the prompt response waits for the reflection's stop (a model call that is still running).
	stopped chan struct{}
}

func (f *fakeReflectPi) start(t *testing.T, s *session) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &piProc{stdin: inW, stderr: newTailBuffer(1024), pending: map[string]chan piResponse{}, done: make(chan struct{}), onUIRequest: s.onUIRequest}
	s.pi = p
	go p.readLoop(outR)
	var wmu sync.Mutex
	write := func(v any) {
		raw, _ := json.Marshal(v)
		wmu.Lock()
		_, _ = outW.Write(append(raw, '\n'))
		wmu.Unlock()
	}
	uiReplies := map[string]chan string{}
	var umu sync.Mutex
	dialog := func(id, title string, payload any) string {
		ch := make(chan string, 1)
		umu.Lock()
		uiReplies[id] = ch
		umu.Unlock()
		raw, _ := json.Marshal(payload)
		write(map[string]any{"type": "extension_ui_request", "id": id, "method": "input", "title": title, "placeholder": string(raw)})
		return <-ch
	}
	t.Cleanup(func() { _ = inW.Close(); _ = outW.Close() })
	go func() {
		sc := bufio.NewScanner(inR)
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var cmd map[string]any
			if json.Unmarshal(sc.Bytes(), &cmd) != nil {
				continue
			}
			if cmd["type"] == "extension_ui_response" {
				umu.Lock()
				ch := uiReplies[cmd["id"].(string)]
				umu.Unlock()
				v, _ := cmd["value"].(string)
				ch <- v
				continue
			}
			msg, _ := cmd["message"].(string)
			f.mu.Lock()
			f.commands = append(f.commands, msg)
			f.mu.Unlock()
			id := cmd["id"]
			switch {
			case strings.HasPrefix(msg, "/"+reflectStopCommandName+" "):
				close(f.stopped)
				write(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true, "data": map[string]any{"disposition": "handled"}})
			case strings.HasPrefix(msg, "/"+reflectCommandName+" "):
				rid := strings.TrimSpace(strings.TrimPrefix(msg, "/"+reflectCommandName))
				go func() {
					q := dialog("ui-q-"+rid, "vantaloom/reflection", map[string]any{"id": rid})
					var req struct {
						Question string `json:"question"`
					}
					_ = json.Unmarshal([]byte(q), &req)
					f.mu.Lock()
					f.question = req.Question
					f.mu.Unlock()
					if f.answer == nil {
						<-f.stopped
					} else {
						a := map[string]any{"id": rid}
						for k, v := range f.answer {
							a[k] = v
						}
						dialog("ui-a-"+rid, "vantaloom/reflected", a)
					}
					write(map[string]any{"type": "response", "id": id, "command": "prompt", "success": true, "data": map[string]any{"disposition": "handled"}})
				}()
			default:
				write(map[string]any{"type": "response", "id": id, "success": true})
			}
		}
	}()
}

func newReflectSession(t *testing.T, f *fakeReflectPi) *session {
	b := New(strings.NewReader(""), io.Discard, Options{})
	s := &session{b: b, id: "s1", tools: map[string]*toolRun{}, inflight: map[string]context.CancelFunc{},
		waitingPermission: map[string]bool{"call_1": true}, reflectCommand: true, turn: &turn{done: make(chan turnOutcome, 1)}}
	f.stopped = make(chan struct{})
	f.start(t, s)
	return s
}

// pi natively: the question reaches the extension's command, the reply / tool calls / usage come back, nothing else
// is sent to pi (no prompt into the session, no stop).
func TestPiReflectionThroughTheExtensionCommand(t *testing.T) {
	f := &fakeReflectPi{answer: map[string]any{
		"text":      `<DangerDecision>{"action":"cancel","reason":"会删到上级目录"}</DangerDecision>`,
		"toolCalls": []map[string]any{{"name": "bash", "arguments": `{"command":"ls"}`}},
		"usage":     map[string]any{"input": 30, "output": 12, "cacheRead": 9000, "cacheWrite": 0, "totalTokens": 9042},
	}}
	s := newReflectSession(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := s.reflect(ctx, acp.DangerReflectionParams{SessionID: "s1", ToolCallID: "call_1", Question: "危险反思暂停：…", MaxOutputBytes: 16384, TimeoutMs: 5000})
	if res.Error != "" || res.Unsupported != "" || !strings.Contains(res.Text, `"cancel"`) || len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "bash" {
		t.Fatalf("result: %+v", res)
	}
	if res.Usage == nil || res.Usage.CachedReadTokens != 9000 || res.Usage.TotalTokens != 9042 {
		t.Fatalf("usage: %+v", res.Usage)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.question != "危险反思暂停：…" || len(f.commands) != 1 || !strings.HasPrefix(f.commands[0], "/vantaloom-reflect r") {
		t.Fatalf("question %q commands %q", f.question, f.commands)
	}
	if s.reflection != nil {
		t.Fatal("the reflection is still registered")
	}
}

// Only a call that waits for its permission answer, and only with the extension's command loaded (otherwise
// "/vantaloom-reflect" would be queued into the turn as a user message).
func TestPiReflectionPreconditions(t *testing.T) {
	f := &fakeReflectPi{answer: map[string]any{"text": "x"}}
	s := newReflectSession(t, f)
	ctx := context.Background()
	if res := s.reflect(ctx, acp.DangerReflectionParams{ToolCallID: "call_9", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("a call that is not waiting: %+v", res)
	}
	s.reflectCommand = false
	if res := s.reflect(ctx, acp.DangerReflectionParams{ToolCallID: "call_1", Question: "q"}); res.Unsupported == "" {
		t.Fatalf("no reflection command: %+v", res)
	}
	if len(f.commands) != 0 {
		t.Fatalf("pi was sent %q", f.commands)
	}
	var list []piCommand
	_ = json.Unmarshal([]byte(`[{"name":"vantaloom-reflect","source":"extension","sourceInfo":{"path":"/x/`+extensionFile+`"}},
		{"name":"vantaloom-reflect","source":"prompt","sourceInfo":{"path":"/u/prompts/vantaloom-reflect.md"}}]`), &list)
	if !hasReflectCommand(list) || hasReflectCommand(list[1:]) {
		t.Fatal("hasReflectCommand must accept only the bridge extension's command")
	}
}

// A timeout and a stop both abort the extension's model request (/vantaloom-reflect-stop).
func TestPiReflectionTimeoutAndStopAbortTheRequest(t *testing.T) {
	for _, stopByHost := range []bool{false, true} {
		f := &fakeReflectPi{} // the model never answers
		s := newReflectSession(t, f)
		ctx, cancel := context.WithCancel(context.Background())
		timeout := 300
		if stopByHost {
			timeout = 10000
			go func() { time.Sleep(200 * time.Millisecond); cancel() }()
		}
		res := s.reflect(ctx, acp.DangerReflectionParams{ToolCallID: "call_1", Question: "q", TimeoutMs: timeout})
		cancel()
		select {
		case <-f.stopped:
		case <-time.After(5 * time.Second):
			t.Fatalf("stopByHost=%v: the extension's request was not aborted (%+v)", stopByHost, res)
		}
		want := "反思超时"
		if stopByHost {
			want = "运行被停止"
		}
		if !strings.Contains(res.Error, want) {
			t.Fatalf("stopByHost=%v: %+v", stopByHost, res)
		}
	}
}
