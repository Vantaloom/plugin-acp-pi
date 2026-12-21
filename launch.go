package main

// The launch plan: a throwaway pi config folder per launch (settings, models, the user's instructions brought in
// read-only), the bridge as the process the host starts, and what the Vantaloom mount carries for pi on each track.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"vantaloom.dev/plugins/acp-pi/bridge"
	"vantaloom.dev/plugins/acp-pi/sessions"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/llmwire"
)

const (
	gatewayProvider = "vantaloom"
	directProvider  = "vantaloom-direct"
	// envAPIKey carries the key models.json refers to ("$VTL_PI_API_KEY"): never written to disk.
	envAPIKey = "VTL_PI_API_KEY"
	// envHeader prefixes the direct endpoint's extra request headers, referred to the same way.
	envHeader = "VTL_PI_HEADER_"
	// The web tools: pi has none of its own, so they come from the search plugin on every track.
	pluginWebSearchTool = "vantaloom_web_search"
	pluginWebReadTool   = "vantaloom_web_read"
)

// vantaloomToolsPiHasNatively: with its own tools kept, pi reads, writes and searches files itself (one tool per job).
// Commands are not among them: pi's bash runs only in the foreground, so Vantaloom's command and process tools stay
// mounted for background commands (servers, watchers, long builds) and the process panel — as for Claude Code and Codex.
var vantaloomToolsPiHasNatively = []string{
	"vantaloom_read_file",
	"vantaloom_write_file",
	"vantaloom_edit_file",
	"vantaloom_glob",
	"vantaloom_grep",
}

// vantaloomCommandTools: background commands and their processes, which pi has no tool for.
var vantaloomCommandTools = []string{
	"vantaloom_exec",
	"vantaloom_process_output",
	"vantaloom_process_input",
	"vantaloom_process_kill",
}

func customizePiLaunch(ctx context.Context, req *acphostv1.PrepareLaunchRequest, draft *adapterkit.LaunchDraft) error {
	track := draft.EffectiveTrackMode
	direct := track == acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT
	if !direct && track != acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY {
		return errors.New("pi 在 Vantaloom 里只有「Vantaloom 网关」与「专属直连」两档（官方订阅一档以后统一做）")
	}
	rtDir := strings.TrimSpace(req.GetRuntimeDataDir())
	if rtDir == "" {
		return errors.New("runtime_data_dir is required")
	}
	selfExe, err := os.Executable()
	if err != nil {
		return err
	}
	// Fail at launch, with the fix named, rather than inside the session.
	version, err := piVersionOf(ctx, draft.ResolvedUnderlyingBin, draft.AliasPrefixArgs)
	if err != nil {
		return err
	}
	if !bridge.VersionAtLeast(version, bridge.MinPiVersion) {
		return fmt.Errorf("pi %s 太旧，至少需要 %s：请在 pi 的设置页重新安装（更新）", version, bridge.MinPiVersion)
	}
	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	agentDir := filepath.Join(rtDir, "pi-agent-"+stamp)
	if err := os.MkdirAll(filepath.Join(agentDir, "sessions"), 0o700); err != nil {
		return fmt.Errorf("create pi's config folder: %w", err)
	}
	draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, agentDir)

	userAgentDir, err := sessions.DefaultAgentDir()
	if err != nil {
		return err
	}
	if err := bringUserConfig(userAgentDir, agentDir, req.GetContextSyncDisabled()); err != nil {
		return err
	}

	provider := gatewayProvider
	var models modelsFile
	if direct {
		provider = directProvider
		models, err = directModels(req)
	} else {
		models, err = gatewayModels(req)
	}
	if err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(agentDir, "models.json"), models); err != nil {
		return err
	}
	draft.Env = append(draft.Env, models.env...)

	draft.SessionNewMeta["runtimeDataDir"] = rtDir
	if resumeFile, nativeReady := bridge.PrepareNativeResume(rtDir); nativeReady {
		draft.SessionNewMeta["resumePiSessionFile"] = resumeFile
		draft.SessionNewMeta["nativeSnapshotRestored"] = true
	} else if len(req.GetPriorRounds()) > 0 {
		raw, err := bridge.EncodeRounds(req.GetPriorRounds())
		if err != nil {
			return err
		}
		relay := filepath.Join(rtDir, "pi-relay-"+stamp+".json")
		if err := adapterkit.WritePrivateFile(relay, raw); err != nil {
			return err
		}
		draft.Env = append(draft.Env, bridge.EnvRelayRounds+"="+relay)
		draft.EphemeralCleanupPaths = append(draft.EphemeralCleanupPaths, relay)
	}

	trackName := "gateway"
	if direct {
		trackName = "direct"
	}
	draft.Env = append(draft.Env,
		bridge.EnvAgentDir+"="+agentDir,
		bridge.EnvProvider+"="+provider,
		bridge.EnvTrack+"="+trackName,
		bridge.EnvVersion+"="+version,
	)
	if len(draft.AliasPrefixArgs) > 0 {
		raw, err := json.Marshal(draft.AliasPrefixArgs)
		if err != nil {
			return err
		}
		draft.Env = append(draft.Env, bridge.EnvPrefixArgs+"="+string(raw))
	}
	switch {
	case direct:
		// pi keeps its own tools; the mount carries only Vantaloom's cross-agent tools, plus what pi lacks: the web tools
		// and background commands.
		draft.CrossAgentToolsOnly = true
		draft.MountExtraTools = append([]string{pluginWebSearchTool, pluginWebReadTool}, vantaloomCommandTools...)
	case req.GetStripNativeTools():
		draft.Env = append(draft.Env, bridge.EnvStripNative+"=1")
	default:
		draft.MountOmitTools = append([]string(nil), vantaloomToolsPiHasNatively...)
	}
	if mid := strings.TrimSpace(req.GetModelId()); mid != "" {
		draft.SessionNewMeta["modelId"] = mid
	}
	if eff := strings.TrimSpace(req.GetEffort()); eff != "" {
		draft.SessionNewMeta["effort"] = eff
	}
	// models.json lists the conversation's models: a change to that list (or, for a conversation without a list of its
	// own, to the model) needs a new pi.
	draft.ConversationModelsBaked = req.GetConversationModelsRestricted()
	draft.RestartOnModelChange = !req.GetConversationModelsRestricted()

	draft.ExecutablePath = selfExe
	draft.Args = []string{flagBridgePiRPC, draft.ResolvedUnderlyingBin}
	return nil
}

// bringUserConfig puts the user's own pi instructions into the throwaway folder (read-only copies) and, when Vantaloom
// does not take over the user's skills and MCP servers (sync off), points pi at the user's skills and copies the
// user's mcp.json. Prompt templates are the user's slash commands and always come along.
func bringUserConfig(userAgentDir, agentDir string, syncOff bool) error {
	if rule := piUserRuleFile(userAgentDir); rule != "" {
		if err := adapterkit.CopyUserFileIfPresent(rule, filepath.Join(agentDir, filepath.Base(rule))); err != nil {
			return fmt.Errorf("bring %s: %w", rule, err)
		}
	}
	settings := map[string]any{"quietStartup": true}
	if dir := filepath.Join(userAgentDir, "prompts"); isDir(dir) {
		settings["prompts"] = []string{dir}
	}
	if syncOff {
		if dir := filepath.Join(userAgentDir, "skills"); isDir(dir) {
			settings["skills"] = []string{dir}
		}
		if err := adapterkit.CopyUserFileIfPresent(filepath.Join(userAgentDir, "mcp.json"), filepath.Join(agentDir, "mcp.json")); err != nil {
			return fmt.Errorf("bring the user's mcp.json: %w", err)
		}
	}
	return writeJSON(filepath.Join(agentDir, "settings.json"), settings)
}

// modelsFile is pi's models.json for one launch, and the environment its values refer to.
type modelsFile struct {
	Providers map[string]any `json:"providers"`
	env       []string
}

type piModel struct {
	ID               string             `json:"id"`
	Name             string             `json:"name,omitempty"`
	Input            []string           `json:"input"`
	Reasoning        bool               `json:"reasoning"`
	ThinkingLevelMap map[string]*string `json:"thinkingLevelMap,omitempty"`
	ContextWindow    uint64             `json:"contextWindow,omitempty"`
	MaxTokens        uint64             `json:"maxTokens,omitempty"`
}

// piLevels are pi's thinking levels above "off"; xhigh and max are offered only when mapped.
var piLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// gatewayModel is a gateway model as pi sees it: the gateway's window, output limit and image support; its effort
// levels are pi's levels of the same name (the others hidden), so the composer's effort is what pi sends.
func gatewayModel(info *acphostv1.SubagentModelInfo) piModel {
	m := piModel{ID: info.GetId(), Name: info.GetLabel(), Input: []string{"text"}, ContextWindow: info.GetContextWindow(), MaxTokens: info.GetMaxOutputTokens()}
	if info.GetSupportsVision() {
		m.Input = []string{"text", "image"}
	}
	if len(info.GetEfforts()) > 0 {
		m.Reasoning = true
		have := map[string]bool{}
		for _, e := range info.GetEfforts() {
			have[strings.ToLower(strings.TrimSpace(e))] = true
		}
		m.ThinkingLevelMap = map[string]*string{}
		for _, l := range piLevels {
			switch {
			case have[l]:
				v := l
				m.ThinkingLevelMap[l] = &v
			case l != "xhigh" && l != "max":
				m.ThinkingLevelMap[l] = nil
			}
		}
	}
	return m
}

func gatewayModels(req *acphostv1.PrepareLaunchRequest) (modelsFile, error) {
	base := adapterkit.EnsureV1URL(req.GetGatewayBaseUrl())
	if base == "" {
		return modelsFile{}, errors.New("the gateway track needs the gateway's address")
	}
	var models []piModel
	for _, info := range req.GetConversationModels() {
		models = append(models, gatewayModel(info))
	}
	if len(models) == 0 {
		return modelsFile{}, errors.New("这个会话没有可用的网关模型：先在会话的「可用模型」里选上")
	}
	return modelsFile{
		Providers: map[string]any{gatewayProvider: map[string]any{
			"name":    "Vantaloom",
			"baseUrl": base,
			"api":     "openai-completions",
			"apiKey":  "$" + envAPIKey,
			// The gateway is an OpenAI-compatible endpoint on loopback: say what it accepts instead of letting pi guess
			// from the address.
			"compat": map[string]any{
				"supportsStore":            false,
				"supportsDeveloperRole":    false,
				"supportsReasoningEffort":  true,
				"thinkingFormat":           "openai",
				"supportsUsageInStreaming": true,
				"maxTokensField":           "max_tokens",
			},
			"models": models,
		}},
		env: []string{envAPIKey + "=vantaloom-local"},
	}, nil
}

func directModels(req *acphostv1.PrepareLaunchRequest) (modelsFile, error) {
	base := llmwire.NormalizeCLIBaseURL(req.GetDirectBaseUrl(), llmwire.CLIURLVersioned)
	if base == "" {
		return modelsFile{}, errors.New("pi 的专属直连需要填直连地址")
	}
	key := strings.TrimSpace(req.GetDirectApiKey())
	if key == "" {
		return modelsFile{}, errors.New("pi 的专属直连需要填密钥")
	}
	var models []piModel
	for _, info := range req.GetConversationModels() {
		id := bridge.ModelIDFor("direct", info.GetId())
		if id == "" {
			continue
		}
		// The direct track knows only the model's id: pi's defaults for its window and output, and every level offered
		// (the endpoint decides what it accepts).
		models = append(models, piModel{ID: id, Name: info.GetLabel(), Input: []string{"text", "image"}, Reasoning: true})
	}
	if len(models) == 0 {
		return modelsFile{}, errors.New("这个会话没有可用的直连模型：先在智能体的直连设置里加模型")
	}
	provider := map[string]any{
		"name":    "Direct",
		"baseUrl": base,
		"api":     "openai-completions",
		"apiKey":  "$" + envAPIKey,
		"models":  models,
	}
	env := []string{envAPIKey + "=" + key}
	if hdrs := req.GetDirectHeaders(); len(hdrs) > 0 {
		refs := map[string]string{}
		i := 0
		for k, v := range hdrs {
			if strings.TrimSpace(k) == "" {
				continue
			}
			name := envHeader + strconv.Itoa(i)
			i++
			refs[strings.TrimSpace(k)] = "$" + name
			env = append(env, name+"="+v)
		}
		if len(refs) > 0 {
			provider["headers"] = refs
		}
	}
	return modelsFile{Providers: map[string]any{directProvider: provider}, env: env}, nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return adapterkit.WritePrivateFile(path, raw)
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
