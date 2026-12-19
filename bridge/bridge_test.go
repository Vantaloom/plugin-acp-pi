package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

func TestPromptInputSplitsTextAndImages(t *testing.T) {
	text, images := promptInput([]acp.ContentBlock{
		acp.TextBlock("look"),
		{Type: "image", Data: "data:image/jpeg;base64,QUJD"},
		{Type: "image", Data: "RA==", MimeType: "image/webp"},
		{Type: "resource_link", URI: "file:///x.txt", Name: "x.txt"},
	})
	if !strings.HasPrefix(text, "look\n\n<attached_resource_link") || len(images) != 2 {
		t.Fatalf("%q %v", text, images)
	}
	if images[0]["data"] != "QUJD" || images[0]["mimeType"] != "image/jpeg" || images[1]["mimeType"] != "image/webp" {
		t.Fatalf("images %v", images)
	}
}

func TestVersionAtLeast(t *testing.T) {
	for _, tc := range []struct {
		have, want string
		ok         bool
	}{{"1.10.0", "1.10.0", true}, {"1.10.1", "1.10.0", true}, {"1.9.9", "1.10.0", false}, {"2.0.0-beta", "1.10.0", true}, {"pi 1.11.2", "1.10.0", true}} {
		if VersionAtLeast(tc.have, tc.want) != tc.ok {
			t.Fatalf("%s >= %s", tc.have, tc.want)
		}
	}
}

// The host's MCP joins the servers already in mcp.json; its token stays in the environment.
func TestMCPConfigKeepsTheTokenOffDisk(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, mcpFile), []byte(`{"mcpServers":{"user-gh":{"url":"https://gh"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := writeMCPConfig(dir, []acp.McpServerSpec{{Type: "http", Name: "vantaloom-x", URL: "http://127.0.0.1:5000/mcp",
		Headers: []acp.HttpHeaderKV{{Name: "Authorization", Value: "Bearer TOKEN-123"}}}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, mcpFile))
	if strings.Contains(string(raw), "TOKEN-123") || len(env) != 1 || env[0] != mcpHeaderEnv+"0=Bearer TOKEN-123" {
		t.Fatalf("file %s env %v", raw, env)
	}
	var doc struct {
		McpServers map[string]map[string]any `json:"mcpServers"`
	}
	_ = json.Unmarshal(raw, &doc)
	host := doc.McpServers[hostMCPName]
	if doc.McpServers["user-gh"] == nil || host["exposure"] != "direct" || host["url"] != "http://127.0.0.1:5000/mcp" {
		t.Fatalf("servers %v", doc.McpServers)
	}
	if _, err := writeMCPConfig(dir, []acp.McpServerSpec{{Type: "acp", ServerID: "s"}}); err == nil {
		t.Fatal("pi cannot take an MCP-over-ACP server")
	}
}

func TestPiCommandsLeaveOutBuiltinExtensions(t *testing.T) {
	var list []piCommand
	_ = json.Unmarshal([]byte(`[
		{"name":"llama","source":"extension","sourceInfo":{"source":"builtin","path":"builtin:llama.cpp"}},
		{"name":"fix-tests","description":"Fix","source":"prompt","sourceInfo":{"source":"local","path":"/u/prompts/fix-tests.md"}},
		{"name":"skill:pdf","source":"skill","sourceInfo":{"source":"auto"}},
		{"name":"mine","source":"extension","sourceInfo":{"source":"local","path":"/x/`+extensionFile+`"}}]`), &list)
	var names []string
	for _, c := range piCommands(list) {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "fix-tests,skill:pdf" {
		t.Fatalf("commands %v", names)
	}
}

// The model pi is switched to on the direct track is the id models.json lists: the conversation's id after its
// "channel::" prefix, whether it comes with session/new or with a later switch.
func TestModelIDForDirectTrack(t *testing.T) {
	for _, c := range []struct{ track, in, want string }{
		{"direct", "ch_1::swe-2-1-medium", "swe-2-1-medium"},
		{"direct", "gpt-x", "gpt-x"},
		{"direct", " ch_1:: ", "ch_1::"},
		{"gateway", "ch_1::swe-2-1-medium", "ch_1::swe-2-1-medium"},
		{"", "default", "default"},
	} {
		if got := ModelIDFor(c.track, c.in); got != c.want {
			t.Errorf("ModelIDFor(%q, %q) = %q, want %q", c.track, c.in, got, c.want)
		}
	}
}
