package main

// The user-level instructions, skills and MCP servers pi reads. Vantaloom runs pi on a throwaway config folder
// (launch.go), so of the user's `~/.pi/agent` only what the launch brings in is read: the AGENTS.md (always, read-only)
// and — when syncing them into Vantaloom is turned off — the skills folder and mcp.json. `~/.agents/skills` pi reads
// from the real home in every mode (KeepsOwnSkillsAllTracks).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"vantaloom.dev/plugins/acp-pi/sessions"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

// piTrackModes: pi runs on the gateway and direct tracks only.
var piTrackModes = []acphostv1.AgentTrackMode{
	acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT,
	acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY,
}

// piUserRuleFile is the user-level instructions file pi reads in its agent folder: AGENTS.override.md wins over
// AGENTS.md / CLAUDE.md in the same folder ("" when there is none).
func piUserRuleFile(agentDir string) string {
	for _, name := range []string{"AGENTS.override.md", "AGENTS.md", "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD"} {
		p := filepath.Join(agentDir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func piContextSources(_ context.Context) ([]*acphostv1.AgentContextSource, error) {
	agentDir, err := sessions.DefaultAgentDir()
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home directory: %w", err)
	}
	var out []*acphostv1.AgentContextSource
	if rule := piUserRuleFile(agentDir); rule != "" {
		out = adapterkit.AppendSource(out, adapterkit.RuleFileSource(rule, "user", piTrackModes))
	}
	out = append(out, adapterkit.ScanSkills(filepath.Join(agentDir, "skills"), "user", piTrackModes)...)
	out = append(out, adapterkit.ScanSkills(filepath.Join(home, ".agents", "skills"), "user", piTrackModes)...)
	cfg := filepath.Join(agentDir, "mcp.json")
	servers, err := piMcpServers(cfg)
	if err != nil {
		// A broken mcp.json is reported, not allowed to hide the rest.
		return append(out, &acphostv1.AgentContextSource{
			Kind: adapterkit.SourceMCP, Name: filepath.Base(cfg), Path: cfg, Scope: "user",
			Detail: err.Error(), Status: "error", Modes: slices.Clone(piTrackModes), Exists: true,
		}), nil
	}
	return append(out, servers...), nil
}

type piMcpEntry struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Type    string            `json:"type"`
	Enabled *bool             `json:"enabled"`
}

// piMcpServers reads pi's mcp.json (`{"mcpServers": {name: {command|url, ...}}}`) into context sources; secrets in
// env / headers are reported by name only.
func piMcpServers(path string) ([]*acphostv1.AgentContextSource, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && strings.TrimSpace(string(raw)) == "") {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var doc struct {
		McpServers map[string]piMcpEntry `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	names := make([]string, 0, len(doc.McpServers))
	for n := range doc.McpServers {
		if strings.TrimSpace(n) != "" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	out := make([]*acphostv1.AgentContextSource, 0, len(names))
	for _, n := range names {
		e := doc.McpServers[n]
		disabled := e.Enabled != nil && !*e.Enabled
		src := &acphostv1.AgentContextSource{Kind: adapterkit.SourceMCP, Name: n, Path: path, Scope: "user",
			Modes: slices.Clone(piTrackModes), Exists: true}
		switch {
		case strings.TrimSpace(e.Command) != "":
			safe, secret := adapterkit.ScrubMCPVariables(e.Env)
			src.Detail = e.Command
			src.Mcp = &acphostv1.AgentContextMcpDecl{Transport: "stdio", Command: e.Command, Args: slices.Clone(e.Args),
				SafeEnv: safe, SecretEnvKeys: secret, DisabledInSource: disabled}
		case strings.TrimSpace(e.URL) != "":
			safe, secret := adapterkit.ScrubMCPVariables(e.Headers)
			src.Detail = adapterkit.MCPAddressForDisplay(e.URL)
			src.Mcp = &acphostv1.AgentContextMcpDecl{Transport: "http", Url: e.URL, SafeHeaders: safe, SecretHeaderKeys: secret,
				DisabledInSource: disabled}
		default:
			// A project-style override without command / url (only enabled / exposure): nothing to report.
			continue
		}
		if disabled {
			src.Status = "disabled"
		}
		out = append(out, src)
	}
	return out, nil
}
