package bridge

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/sessiontools"
	"vantaloom.dev/sdk/go/proc"
)

//go:embed extension/vantaloom-bridge.mjs
var extensionSource []byte

// writeExtension puts the bridge's pi extension into the config folder (it is loaded with -e).
func writeExtension(agentDir string) (string, error) {
	path := filepath.Join(agentDir, extensionFile)
	if err := os.WriteFile(path, extensionSource, 0o600); err != nil {
		return "", fmt.Errorf("write the pi extension: %w", err)
	}
	return path, nil
}

// extensionTool is a session tool as the extension registers it with pi.
type extensionTool struct {
	Name        string          `json:"name"`
	Label       string          `json:"label"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	ReadOnly    bool            `json:"readOnly"`
}

// bridgeSpec is what the extension reads at load: the tools to register and which tools ask / stay in a /plan turn.
type bridgeSpec struct {
	Tools            []extensionTool `json:"tools"`
	GatedTools       []string        `json:"gatedTools"`
	ReadOnlyBuiltins []string        `json:"readOnlyBuiltins"`
	HostMCPPrefix    string          `json:"hostMcpPrefix"`
}

func writeBridgeSpec(agentDir string, tools map[string]sessiontools.SessionToolSpec) (string, error) {
	spec := bridgeSpec{GatedTools: piGatedTools, ReadOnlyBuiltins: piReadOnlyTools, HostMCPPrefix: "mcp__" + hostMCPName + "__"}
	names := make([]string, 0, len(tools))
	for n := range tools {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		t := tools[n]
		spec.Tools = append(spec.Tools, extensionTool{Name: t.Name, Label: firstNonEmpty(t.Title, t.Name), Description: t.Description,
			Parameters: t.InputSchema, ReadOnly: t.ReadOnly})
	}
	raw, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(agentDir, specFile)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", fmt.Errorf("write the bridge spec: %w", err)
	}
	return path, nil
}

// writeMCPConfig adds the host's MCP server to the config folder's mcp.json (keeping what the launch plan put there),
// exposed directly to the model. Its request headers (the host's token) go into environment variables the entry
// refers to, so no secret is written to disk. Returns those variables for pi's environment.
func writeMCPConfig(agentDir string, servers []acp.McpServerSpec) ([]string, error) {
	var host *acp.McpServerSpec
	for i := range servers {
		if strings.EqualFold(servers[i].Type, "http") || (servers[i].Type == "" && strings.TrimSpace(servers[i].URL) != "") {
			host = &servers[i]
			break
		}
	}
	if host == nil {
		if len(servers) > 0 {
			return nil, fmt.Errorf("pi takes MCP servers over HTTP; session/new gave %q", servers[0].Type)
		}
		return nil, nil
	}
	path := filepath.Join(agentDir, mcpFile)
	cfg := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	all, _ := cfg["mcpServers"].(map[string]any)
	if all == nil {
		all = map[string]any{}
	}
	var env []string
	headers := map[string]string{}
	for i, h := range host.Headers {
		name := strings.TrimSpace(h.Name)
		if name == "" {
			continue
		}
		key := mcpHeaderEnv + strconv.Itoa(i)
		env = append(env, key+"="+h.Value)
		headers[name] = "${" + key + "}"
	}
	entry := map[string]any{
		"url":         strings.TrimSpace(host.URL),
		"exposure":    "direct",
		"description": "Vantaloom: workspace, browser, sessions and installed tools",
		// Vantaloom's tools bound their own waits (a command goes to the background, a wait is capped at ten minutes).
		"timeout": 900,
	}
	if len(headers) > 0 {
		entry["headers"] = headers
	}
	all[hostMCPName] = entry
	cfg["mcpServers"] = all
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return env, nil
}

var versionRe = regexp.MustCompile(`\d+\.\d+\.\d+`)

// ProbeVersion asks pi for its version (`pi --version`). The adapter caches the answer per binary and passes it in
// (EnvVersion); the bridge only probes when it was not given one.
func ProbeVersion(ctx context.Context, piPath string, prefix []string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	mp, err := proc.Start(vctx, proc.Spec{Path: piPath, Args: append(slices.Clone(prefix), "--version"), Env: append(os.Environ(), "PI_OFFLINE=1"), Stdout: &out, Stderr: &errOut})
	if err != nil {
		return "", fmt.Errorf("run %s --version: %w", piPath, err)
	}
	werr := mp.Wait()
	v := versionRe.FindString(out.String())
	if v == "" {
		return "", fmt.Errorf("%s --version printed no version (%v): %s", piPath, werr, shortText(out.String()+errOut.String(), 300))
	}
	return v, nil
}

// VersionAtLeast compares dotted numeric versions.
func VersionAtLeast(have, want string) bool {
	h, w := versionParts(have), versionParts(want)
	for i := range 3 {
		if h[i] != w[i] {
			return h[i] > w[i]
		}
	}
	return true
}

func versionParts(v string) [3]int {
	var out [3]int
	for i, p := range strings.SplitN(versionRe.FindString(v), ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

// sessionTools are Vantaloom's session tools this pi gets, as the host allows them: the plan always; questions when
// the host answers form elicitations; the sub-agent tools when it runs sub-agents for this session (or this session
// is one).
func (b *Bridge) sessionTools() map[string]sessiontools.SessionToolSpec {
	out := map[string]sessiontools.SessionToolSpec{}
	add := func(specs []sessiontools.SessionToolSpec) {
		for _, t := range specs {
			out[t.Name] = t
		}
	}
	add(b.planTools.SessionTools())
	add(sessiontools.NewAskUserToolProvider(b.askUser, b.clientForms.Load).SessionTools())
	add(sessiontools.NewSubagentToolProvider(b.callHost, b.clientSubagents.Load, b.clientSubagentOf.Load, b.clientInbox.Load).SessionTools())
	return out
}

func (b *Bridge) askUser(ctx context.Context, sessionID string, params acp.ElicitationCreateParams) (acp.ElicitationCreateResult, error) {
	params.SessionID = sessionID
	var res acp.ElicitationCreateResult
	err := b.callHost(ctx, acp.MethodElicitationCreate, params, &res)
	return res, err
}
