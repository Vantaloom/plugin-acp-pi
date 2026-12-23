package bridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

// hostTools plays Vantaloom's MCP server: one command tool; onCall runs while pi waits for the result.
type hostTools struct {
	mu     sync.Mutex
	params []json.RawMessage
	onCall func()
}

func (m *hostTools) mount(t *testing.T) []acp.McpServerSpec {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&q) != nil {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if len(q.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		switch q.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "vantaloom", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "vantaloom_exec", "description": "run a command",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}}}}}
		case "tools/call":
			m.mu.Lock()
			m.params = append(m.params, q.Params)
			m.mu.Unlock()
			m.onCall()
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ran"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": q.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return []acp.McpServerSpec{{Name: "vantaloom", Type: "http", URL: srv.URL}}
}

// Vantaloom decides about its own tools while pi waits for the MCP result: a reflection on that call is answered.
func TestE2EReflectionOnAHostToolCall(t *testing.T) {
	tools := &hostTools{}
	e := startE2E(t, e2eConfig{mcp: tools.mount(t), strip: true})
	called := false
	e.llm.setRespond(func(req map[string]any) fakeReply {
		switch {
		case strings.Contains(requestText(req), "THINK-AGAIN"):
			return fakeReply{text: "<DangerDecision>keep</DangerDecision>"}
		case !called:
			called = true
			return fakeReply{tools: []fakeToolCall{{"mcp__vantaloom__vantaloom_exec", map[string]any{"command": "echo hi"}}}}
		}
		return fakeReply{text: "done"}
	})
	ask := func(id string) (res acp.DangerReflectionResult) {
		if err := e.call(acp.MethodVantaloomDangerReflection, acp.DangerReflectionParams{SessionID: e.session, ToolCallID: id, Question: "THINK-AGAIN"}, &res); err != nil {
			res.Error = err.Error()
		}
		return res
	}
	id := ""
	var during acp.DangerReflectionResult
	tools.onCall = func() {
		id, _ = e.host.waitUpdate(toolUpdate("mcp__vantaloom__vantaloom_exec", "in_progress"), "the call")["toolCallId"].(string)
		during = ask(id)
	}
	e.mustRound("r1", "run the command")
	t.Logf("tools/call params: %s", tools.params)
	if !strings.Contains(during.Text, "keep") || during.Error != "" || during.Unsupported != "" {
		t.Fatalf("reflection during the call %s: %+v", id, during)
	}
	if after := ask(id); after.Unsupported == "" {
		t.Fatalf("a finished call was reflected on: %+v", after)
	}
}
