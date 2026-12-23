package bridge

// End-to-end harness: a real pi (VTL_PI_E2E_BIN, the release binary for this platform), a scripted OpenAI-compatible
// model server, and a fake host on the other end of the bridge's ACP connection. The tests skip when no pi is given;
// the cloud Linux / macOS runs set it (docs/research/v3-roadmap-2026-12/L40-pi-acp-should.md §9 C).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// ── scripted model ──────────────────────────────────────────────────────────────────────────────────────────────

type fakeToolCall struct {
	name string
	args any
}

type fakeReply struct {
	text     string
	thinking string
	tools    []fakeToolCall
	hold     chan struct{} // the reply waits for this to close (a turn that is still "thinking")
	status   int           // non-zero: answer with this HTTP status and an error body
	cut      bool          // the connection breaks after half the text
	broken   string        // after half the text, an error event with these words (the gateway's own way to say it)
	failure  string        // the error's text (default "scripted failure <status>")
}

type fakeLLM struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	script   []fakeReply
	next     int
	requests []map[string]any
	arrived  chan struct{}
	// respond, when set, answers instead of the script, and the usage it reports is the request's own size.
	respond func(req map[string]any) fakeReply
}

func newFakeLLM(t *testing.T, script ...fakeReply) *fakeLLM {
	f := &fakeLLM{t: t, script: script, arrived: make(chan struct{}, 64)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLLM) baseURL() string { return f.srv.URL + "/v1" }

func (f *fakeLLM) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{map[string]any{"id": "fake-model"}}})
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.requests = append(f.requests, body)
	var rep fakeReply
	used := 1200
	if f.respond != nil {
		rep, used = f.respond(body), requestTokens(body)
	} else if f.next < len(f.script) {
		rep = f.script[f.next]
		f.next++
	} else {
		rep = fakeReply{text: "(script exhausted)"}
	}
	f.mu.Unlock()
	f.arrived <- struct{}{}
	if rep.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		msg := rep.failure
		if msg == "" {
			msg = fmt.Sprintf("scripted failure %d", rep.status)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": "server_error"}})
		return
	}
	if rep.hold != nil {
		select {
		case <-rep.hold:
		case <-r.Context().Done():
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(delta map[string]any, finish any) {
		chunk := map[string]any{"id": "c", "object": "chat.completion.chunk", "model": body["model"],
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		raw, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		if fl != nil {
			fl.Flush()
		}
	}
	if rep.thinking != "" {
		send(map[string]any{"role": "assistant", "reasoning_content": rep.thinking}, nil)
	}
	if rep.text != "" {
		half := len(rep.text) / 2
		send(map[string]any{"role": "assistant", "content": rep.text[:half]}, nil)
		if rep.cut {
			panic(http.ErrAbortHandler)
		}
		if rep.broken != "" {
			raw, _ := json.Marshal(map[string]any{"error": map[string]any{"message": rep.broken, "type": "server_error"}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			return
		}
		send(map[string]any{"content": rep.text[half:]}, nil)
	}
	finish := "stop"
	if len(rep.tools) > 0 {
		var calls []any
		for i, tc := range rep.tools {
			args, _ := json.Marshal(tc.args)
			calls = append(calls, map[string]any{"index": i, "id": fmt.Sprintf("call_%d_%d", len(f.requests), i), "type": "function",
				"function": map[string]any{"name": tc.name, "arguments": string(args)}})
		}
		send(map[string]any{"role": "assistant", "tool_calls": calls}, nil)
		finish = "tool_calls"
	}
	send(map[string]any{}, finish)
	usage, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "choices": []any{},
		"usage": map[string]any{"prompt_tokens": used, "completion_tokens": 34, "total_tokens": used + 34}})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", usage)
}

// request returns the i-th model request (waiting for it).
func (f *fakeLLM) request(i int) map[string]any {
	deadline := time.After(60 * time.Second)
	for {
		f.mu.Lock()
		if i < len(f.requests) {
			r := f.requests[i]
			f.mu.Unlock()
			return r
		}
		f.mu.Unlock()
		select {
		case <-f.arrived:
		case <-deadline:
			f.t.Fatalf("model request %d never came", i)
		}
	}
}

func (f *fakeLLM) setRespond(respond func(map[string]any) fakeReply) {
	f.mu.Lock()
	f.respond = respond
	f.mu.Unlock()
}

// last is the newest request that offers tools: the agent's own, not a summary.
func (f *fakeLLM) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if len(requestTools(f.requests[i])) > 0 {
			return f.requests[i]
		}
	}
	f.t.Fatal("the model was never asked")
	return nil
}

func requestTokens(r map[string]any) int { return len(requestText(r)) / 4 }

func (f *fakeLLM) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// requestText is everything a request says (messages and tools), for contains-checks.
func requestText(r map[string]any) string {
	raw, _ := json.Marshal(r)
	return string(raw)
}

func requestTools(r map[string]any) []string {
	var out []string
	tools, _ := r["tools"].([]any)
	for _, t := range tools {
		if fn, ok := t.(map[string]any)["function"].(map[string]any); ok {
			name, _ := fn["name"].(string)
			out = append(out, name)
		}
	}
	return out
}

// ── fake host ───────────────────────────────────────────────────────────────────────────────────────────────────

type fakeHost struct {
	t    *testing.T
	peer *acp.Peer

	mu          sync.Mutex
	updates     []map[string]any
	changed     chan struct{}
	permissions []acp.RequestPermissionParams
	takes       []string
	inbox       map[string][]string
	allow       func(p acp.RequestPermissionParams) bool
	elicit      func(p acp.ElicitationCreateParams) acp.ElicitationCreateResult
}

type e2e struct {
	t        *testing.T
	host     *fakeHost
	llm      *fakeLLM
	bridge   *Bridge
	session  string
	workDir  string
	agentDir string
}

type e2eConfig struct {
	settings    map[string]any
	extraModels []map[string]any
	relay       []byte
	mcp         []acp.McpServerSpec
	strip       bool
	noInbox     bool
}

var (
	e2eVersionOnce sync.Once
	e2eVersion     string
	e2eVersionErr  error
)

// piForTest is the pi release binary under test and its version, probed once per test process (as the adapter does
// once per binary): a probe per scenario is a cold start per scenario, which a loaded machine can push past a timeout.
func piForTest(t *testing.T) (string, string) {
	bin := strings.TrimSpace(os.Getenv("VTL_PI_E2E_BIN"))
	if bin == "" {
		t.Skip("VTL_PI_E2E_BIN is not set (path of a pi release binary)")
	}
	e2eVersionOnce.Do(func() { e2eVersion, e2eVersionErr = ProbeVersion(context.Background(), bin, nil) })
	if e2eVersionErr != nil {
		t.Fatalf("pi --version: %v", e2eVersionErr)
	}
	return bin, e2eVersion
}

func startE2E(t *testing.T, cfg e2eConfig, script ...fakeReply) *e2e {
	t.Helper()
	piBin, piVer := piForTest(t)
	llm := newFakeLLM(t, script...)
	agentDir := t.TempDir()
	workDir := t.TempDir()
	models := []map[string]any{{"id": "fake-model", "name": "Fake", "contextWindow": 64000, "maxTokens": 4096, "input": []string{"text"}}}
	models = append(models, cfg.extraModels...)
	writeTestJSON(t, filepath.Join(agentDir, "models.json"), map[string]any{"providers": map[string]any{"vantaloom": map[string]any{
		"baseUrl": llm.baseURL(), "api": "openai-completions", "apiKey": "$VTL_PI_API_KEY",
		"compat": map[string]any{"supportsStore": false, "supportsDeveloperRole": false, "supportsReasoningEffort": true,
			"thinkingFormat": "openai", "maxTokensField": "max_tokens"},
		"models": models,
	}}})
	settings := map[string]any{"quietStartup": true}
	for k, v := range cfg.settings {
		settings[k] = v
	}
	writeTestJSON(t, filepath.Join(agentDir, "settings.json"), settings)
	if err := os.MkdirAll(filepath.Join(agentDir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvAgentDir, agentDir)
	t.Setenv("VTL_PI_API_KEY", "test-key")

	opts := Options{PiPath: piBin, AgentDir: agentDir, Provider: "vantaloom", Track: "gateway", StripNative: cfg.strip, MinVersion: MinPiVersion, Version: piVer}
	if cfg.relay != nil {
		relay := filepath.Join(t.TempDir(), "relay.json")
		if err := os.WriteFile(relay, cfg.relay, 0o600); err != nil {
			t.Fatal(err)
		}
		opts.RelayRounds = relay
	}
	h2bR, h2bW := io.Pipe()
	b2hR, b2hW := io.Pipe()
	b := New(h2bR, b2hW, opts)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = b.peer.Serve(ctx) }()

	host := &fakeHost{t: t, changed: make(chan struct{}, 1), inbox: map[string][]string{},
		allow: func(acp.RequestPermissionParams) bool { return true }}
	host.peer = acp.NewPeerWithOptions(b2hR, h2bW, acp.PeerOptions{MaxFrameBytes: acp.DefaultMaxFrameBytes})
	host.register()
	go func() { _ = host.peer.Serve(ctx) }()
	t.Cleanup(func() {
		b.Close()
		cancel()
		_ = h2bW.Close()
		_ = b2hW.Close()
	})

	caps := acp.DefaultV1ClientCapabilities()
	if cfg.noInbox {
		delete(caps.Meta, acp.ClientMetaInbox)
	}
	ictx, icancel := context.WithTimeout(ctx, 30*time.Second)
	defer icancel()
	if err := host.peer.Call(ictx, acp.MethodInitialize, acp.InitializeParams{ProtocolVersion: acp.V1ProtocolVersion(), ClientCapabilities: caps}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var res acp.SessionNewResult
	nctx, ncancel := context.WithTimeout(ctx, 60*time.Second)
	defer ncancel()
	if err := host.peer.Call(nctx, acp.MethodSessionNew, acp.SessionNewParams{
		Cwd:          workDir,
		McpServers:   cfg.mcp,
		SystemPrompt: &acp.SystemPromptSpec{Mode: "append", Content: "VANTALOOM-APPENDED-CONTRACT"},
		Meta:         map[string]any{"modelId": "fake-model"},
	}, &res); err != nil {
		t.Fatalf("session/new: %v", err)
	}
	return &e2e{t: t, host: host, llm: llm, bridge: b, session: res.SessionID, workDir: workDir, agentDir: agentDir}
}

func writeTestJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *fakeHost) register() {
	h.peer.OnNotify(acp.MethodSessionUpdate, func(_ context.Context, raw json.RawMessage) {
		var n struct {
			Update map[string]any `json:"update"`
		}
		if json.Unmarshal(raw, &n) == nil {
			h.mu.Lock()
			h.updates = append(h.updates, n.Update)
			h.mu.Unlock()
			select {
			case h.changed <- struct{}{}:
			default:
			}
		}
	})
	h.peer.Handle(acp.MethodSessionRequestPermission, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		h.permissions = append(h.permissions, p)
		allow := h.allow
		h.mu.Unlock()
		if allow(p) {
			return acp.RequestPermissionResult{Outcome: acp.PermissionOutcome{Outcome: "selected", OptionID: "allow_once"}}, nil
		}
		return acp.RequestPermissionResult{Outcome: acp.PermissionOutcome{Outcome: "selected", OptionID: "reject_once"}}, nil
	})
	h.peer.Handle(acp.MethodVantaloomInboxTake, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.InboxTakeParams
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.takes = append(h.takes, p.Moment)
		if q := h.inbox[p.Moment]; len(q) > 0 {
			h.inbox[p.Moment] = q[1:]
			return acp.InboxTakeResult{Text: q[0], Count: 1, TakeID: "t"}, nil
		}
		return acp.InboxTakeResult{}, nil
	})
	h.peer.Handle(acp.MethodElicitationCreate, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.ElicitationCreateParams
		_ = json.Unmarshal(raw, &p)
		h.mu.Lock()
		f := h.elicit
		h.mu.Unlock()
		if f == nil {
			return acp.ElicitationCreateResult{Action: "cancel"}, nil
		}
		return f(p), nil
	})
}

// waitUpdate waits until an update matching pred arrived and returns it.
func (h *fakeHost) waitUpdate(pred func(u map[string]any) bool, what string) map[string]any {
	h.t.Helper()
	deadline := time.After(90 * time.Second)
	seen := 0
	for {
		h.mu.Lock()
		for ; seen < len(h.updates); seen++ {
			if pred(h.updates[seen]) {
				u := h.updates[seen]
				h.mu.Unlock()
				return u
			}
		}
		h.mu.Unlock()
		select {
		case <-h.changed:
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			h.t.Fatalf("no update: %s\nupdates: %s", what, h.dump())
		}
	}
}

func (h *fakeHost) all(pred func(u map[string]any) bool) []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]any
	for _, u := range h.updates {
		if pred(u) {
			out = append(out, u)
		}
	}
	return out
}

func (h *fakeHost) dump() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	for _, u := range h.updates {
		raw, _ := json.Marshal(u)
		b.WriteString(shortText(string(raw), 300) + "\n")
	}
	return b.String()
}

func kindIs(kind string) func(map[string]any) bool {
	return func(u map[string]any) bool { return u["sessionUpdate"] == kind }
}

func toolUpdate(name, status string) func(map[string]any) bool {
	return func(u map[string]any) bool {
		if u["sessionUpdate"] != "tool_call_update" && u["sessionUpdate"] != "tool_call" {
			return false
		}
		meta, _ := u["_meta"].(map[string]any)
		return meta["toolName"] == name && (status == "" || u["status"] == status)
	}
}

func (e *e2e) prompt(text string, meta map[string]any) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var res acp.SessionPromptResult
	err := e.host.peer.Call(ctx, acp.MethodSessionPrompt, acp.SessionPromptParams{SessionID: e.session, Prompt: []acp.ContentBlock{acp.TextBlock(text)}, Meta: meta}, &res)
	return res.StopReason, err
}

func (e *e2e) call(method string, params, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return e.host.peer.Call(ctx, method, params, out)
}

func agentText(h *fakeHost) string {
	var b strings.Builder
	for _, u := range h.all(kindIs("agent_message_chunk")) {
		if c, ok := u["content"].(map[string]any); ok {
			s, _ := c["text"].(string)
			b.WriteString(s)
		}
	}
	return b.String()
}

// lockedBuffer collects the bridge's log lines while a test watches them.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureBridgeLog sends the bridge's log lines (the standard logger, in process here) to a buffer for the rest of
// the test, and still to the test's own output.
func captureBridgeLog(t *testing.T) *lockedBuffer {
	buf := &lockedBuffer{}
	prev := log.Writer()
	log.SetOutput(io.MultiWriter(prev, buf))
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}
