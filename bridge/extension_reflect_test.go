package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The extension half of pi's native reflection, run under node with a stand-in pi: the command asks the bridge for
// the question, sends the model exactly the transcript of pi's last request (custom messages converted the way pi
// converts them) plus one user message, with the session's thinking level and session id, and hands back the reply,
// the model's tool calls (not run) and the usage. Before pi has sent any request there is nothing to reflect on.
func TestExtensionReflectCommandUnderNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	write := func(rel, content string) string {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ext := write("ext/"+extensionFile, string(extensionSource))
	write("ext/node_modules/@earendil-works/pi-coding-agent/package.json", `{"name":"@earendil-works/pi-coding-agent","type":"module","exports":"./index.js"}`)
	write("ext/node_modules/@earendil-works/pi-coding-agent/index.js",
		`export function convertToLlm(m) { return m.map((x) => x.role === "custom" ? { role: "user", content: [{ type: "text", text: x.content }], timestamp: x.timestamp } : x); }`)
	spec := write("spec.json", `{"tools":[],"gatedTools":["bash"],"readOnlyBuiltins":["read"]}`)
	driver := write("driver.mjs", `import { pathToFileURL } from "node:url";
const ext = (await import(pathToFileURL(process.argv[2]).href)).default;
const handlers = {}, commands = {};
ext({ registerTool() {}, on(n, f) { handlers[n] = f; }, registerCommand(n, c) { commands[n] = c; },
  getThinkingLevel: () => "high", getAllTools: () => [], getActiveTools: () => [], setActiveTools() {} });
const asked = [];
let sent = null;
const ctx = {
  model: { id: "m1", provider: "vantaloom" },
  sessionManager: { getSessionId: () => "sess-1" },
  ui: { input: async (title, placeholder) => { asked.push([title, JSON.parse(placeholder)]);
    return title === "vantaloom/reflection" ? JSON.stringify({ question: "Q?", maxOutputBytes: 16384, timeoutMs: 5000 }) : "{}"; } },
  modelRegistry: { streamSimple: (model, context, options) => {
    sent = { model: model.id, messages: context.messages, reasoning: options.reasoning, sessionId: options.sessionId, signal: !!options.signal };
    const text = '<DangerDecision>{"action":"confirm","reflection":"ok"}</DangerDecision>';
    return { async *[Symbol.asyncIterator]() { yield { type: "text_delta", delta: text }; },
      result: async () => ({ role: "assistant", stopReason: "stop",
        content: [{ type: "text", text }, { type: "toolCall", id: "t1", name: "danger_decision", arguments: { action: "confirm" } }],
        usage: { input: 5, output: 7, cacheRead: 100, cacheWrite: 0, totalTokens: 112 } }) };
  } },
};
await commands["vantaloom-reflect"].handler("r0", ctx);
const pass = handlers["context_with_system"]({ messages: [
  { role: "system", content: "SYS", toolsAdded: [{ name: "bash" }], timestamp: 1 },
  { role: "user", content: "清缓存", timestamp: 2 },
  { role: "custom", content: "inbox note", timestamp: 3 }] });
await commands["vantaloom-reflect"].handler("r1", ctx);
console.log(JSON.stringify({ asked, sent, pass: pass === undefined, stop: typeof commands["vantaloom-reflect-stop"]?.handler }));
`)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, driver, ext)
	cmd.Env = append(os.Environ(), "VTL_PI_BRIDGE_SPEC="+spec)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("node: %v\n%s", err, errOut.String())
	}
	var got struct {
		Asked [][2]json.RawMessage `json:"asked"`
		Sent  struct {
			Model     string           `json:"model"`
			Messages  []map[string]any `json:"messages"`
			Reasoning string           `json:"reasoning"`
			SessionID string           `json:"sessionId"`
			Signal    bool             `json:"signal"`
		} `json:"sent"`
		Pass bool   `json:"pass"`
		Stop string `json:"stop"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("driver output %q: %v", out.String(), err)
	}
	if !got.Pass || got.Stop != "function" || len(got.Asked) != 4 {
		t.Fatalf("driver: %s", out.String())
	}
	if a := string(got.Asked[1][1]); !strings.Contains(a, `"id":"r0"`) || !strings.Contains(a, `"unsupported"`) {
		t.Fatalf("before any request: %s", a)
	}
	if string(got.Asked[2][0]) != `"vantaloom/reflection"` || string(got.Asked[2][1]) != `{"id":"r1"}` {
		t.Fatalf("question fetch: %s", out.String())
	}
	var answer reflectionAnswer
	if err := json.Unmarshal(got.Asked[3][1], &answer); err != nil || answer.ID != "r1" || !strings.Contains(answer.Text, `"confirm"`) ||
		len(answer.ToolCalls) != 1 || answer.ToolCalls[0].Name != "danger_decision" || answer.ToolCalls[0].Arguments != `{"action":"confirm"}` ||
		answer.Usage == nil || answer.Usage.CacheRead != 100 || answer.Error != "" {
		t.Fatalf("answer: %s (%v)", got.Asked[3][1], err)
	}
	m := got.Sent.Messages
	if got.Sent.Model != "m1" || got.Sent.Reasoning != "high" || got.Sent.SessionID != "sess-1" || !got.Sent.Signal || len(m) != 4 {
		t.Fatalf("request: %+v", got.Sent)
	}
	if m[0]["role"] != "system" || m[0]["content"] != "SYS" || m[2]["role"] != "user" || m[3]["role"] != "user" {
		t.Fatalf("messages: %+v", m)
	}
	if last, _ := json.Marshal(m[3]["content"]); !strings.Contains(string(last), `"text":"Q?"`) {
		t.Fatalf("appended question: %s", last)
	}
}

func TestExtensionPlanReadOnlyHostMcpAndMachineUriBlock(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	write := func(rel, content string) string {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ext := write("ext/"+extensionFile, string(extensionSource))
	write("ext/node_modules/@earendil-works/pi-coding-agent/package.json", `{"name":"@earendil-works/pi-coding-agent","type":"module","exports":"./index.js"}`)
	write("ext/node_modules/@earendil-works/pi-coding-agent/index.js", `export function convertToLlm(m) { return m; }`)
	spec := write("spec.json", `{"tools":[],"gatedTools":["write","edit","bash"],"readOnlyBuiltins":["read","grep"],"hostMcpPrefix":"mcp__vantaloom__"}`)
	driver := write("driver.mjs", `import { pathToFileURL } from "node:url";
const ext = (await import(pathToFileURL(process.argv[2]).href)).default;
const handlers = {};
let active = [
  "read",
  "write",
  "mcp__vantaloom__vantaloom_remote_read",
  "mcp__vantaloom__vantaloom_remote_search",
  "mcp__vantaloom__vantaloom_remote_write",
  "mcp__vantaloom__vantaloom_whoami"
];
// Simulate pi HTTP MCP loader omitting annotations.readOnlyHint completely:
ext({
  registerTool() {},
  on(n, f) { handlers[n] = f; },
  registerCommand() {},
  getAllTools: () => active.map((name) => ({ name })),
  getActiveTools: () => [...active],
  setActiveTools(next) { active = [...next]; },
});
let planMode = true;
let permissionAsked = 0;
const ctx = {
  ui: {
    input: async (title) => {
      if (title === "vantaloom/turn") return JSON.stringify({ plan: planMode });
      if (title === "vantaloom/permission") { permissionAsked++; return JSON.stringify({ allow: true }); }
      return "{}";
    }
  }
};
await handlers["before_agent_start"]({ messageType: "user" }, ctx);
const planActive = [...active];
planMode = false;
await handlers["before_agent_start"]({ messageType: "user" }, ctx);
const restoredActive = [...active];
const blockedRead = await handlers["tool_call"]({ toolCallId: "tc1", toolName: "read", input: { path: "machine://node-gpu-1/workspace/app.py" } }, ctx);
const blockedWrite = await handlers["tool_call"]({ toolCallId: "tc2", toolName: "write", input: { path: "machine://node-gpu-1/workspace/out.txt" } }, ctx);
const allowedLocalRead = await handlers["tool_call"]({ toolCallId: "tc3", toolName: "read", input: { path: "README.md" } }, ctx);
console.log(JSON.stringify({ planActive, restoredActive, blockedRead, blockedWrite, allowedLocalRead: allowedLocalRead === undefined, permissionAsked }));
`)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, driver, ext)
	cmd.Env = append(os.Environ(), "VTL_PI_BRIDGE_SPEC="+spec)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("node: %v\n%s", err, errOut.String())
	}
	var got struct {
		PlanActive       []string `json:"planActive"`
		RestoredActive   []string `json:"restoredActive"`
		BlockedRead      struct {
			Block  bool   `json:"block"`
			Reason string `json:"reason"`
		} `json:"blockedRead"`
		BlockedWrite struct {
			Block  bool   `json:"block"`
			Reason string `json:"reason"`
		} `json:"blockedWrite"`
		AllowedLocalRead bool `json:"allowedLocalRead"`
		PermissionAsked  int  `json:"permissionAsked"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out.String())
	}
	wantPlan := "read,mcp__vantaloom__vantaloom_remote_read,mcp__vantaloom__vantaloom_remote_search,mcp__vantaloom__vantaloom_whoami"
	if strings.Join(got.PlanActive, ",") != wantPlan {
		t.Fatalf("/plan tools = %v, want %s", got.PlanActive, wantPlan)
	}
	if len(got.RestoredActive) != 6 {
		t.Fatalf("restored tools = %v", got.RestoredActive)
	}
	if !got.BlockedRead.Block || !strings.Contains(got.BlockedRead.Reason, "vantaloom_remote_read") {
		t.Fatalf("expected machine:// read block, got %+v", got.BlockedRead)
	}
	if !got.BlockedWrite.Block || !strings.Contains(got.BlockedWrite.Reason, "vantaloom_remote_write") || got.PermissionAsked != 0 {
		t.Fatalf("expected machine:// write blocked before permission prompt, got %+v asked=%d", got.BlockedWrite, got.PermissionAsked)
	}
	if !got.AllowedLocalRead {
		t.Fatalf("local read should pass through")
	}
}
