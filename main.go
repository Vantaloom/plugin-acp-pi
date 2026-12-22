// Binary `vantaloom-plugin-acp-pi` is the standalone ACP adapter plugin providing `acp.adapter.pi` for the open-source
// pi coding agent (earendil-works/pi):
//   - Its own ACP bridge (`--bridge-pi-rpc <pi>`): speaks ACP to the host and pi's native JSONL RPC (`pi --mode rpc`)
//     to one pi process per session (bridge/).
//   - pi keeps nothing of the user's: every launch gets a throwaway pi config folder (models, MCP, settings, the bridge's
//     pi extension, pi's own session files) under the conversation's runtime folder, removed when the process ends.
//   - pi's missing pieces (permission prompts, plan / question tools, sub-agents, inbox delivery at turn boundaries)
//     come from the pi extension shipped in this plugin, which only relays to the bridge.
//   - Gateway and direct tracks; pi has no official subscription track here (L41 handles pi's account logins later).
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"vantaloom.dev/plugins/acp-pi/bridge"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
	"vantaloom.dev/sdk/go/llmwire"
)

const flagBridgePiRPC = "--bridge-pi-rpc"

func piAdapterSpec() adapterkit.Spec {
	return adapterkit.Spec{
		PluginID:       "official.acp-pi",
		RuntimeID:      "pi",
		DisplayName:    "pi",
		SortOrder:      40,
		GovernanceTier: acphostv1.AgentGovernanceTier_AGENT_GOVERNANCE_TIER_L1_STRIPPABLE,
		CandidateBins:  []string{"pi"},
		// pi connects the Vantaloom mount itself (its built-in MCP client, streamable HTTP).
		SupportsMcpOverACP:      false,
		SupportsGatewayOverride: true,
		SupportsDirectEndpoint:  true,
		// The direct track speaks OpenAI Chat Completions; pi's client wants the `/v1` base.
		DirectURLShape:               llmwire.CLIURLVersioned,
		SupportsSessionImport:        true,
		SupportsSessionExport:        true,
		SupportsHistoryRelay:         true,
		SupportsOfficialSubscription: false,
		HasBuiltinACPBridge:          true,
		DispatchesHostSubagents:      true,
		AcceptsContextGuardian:       true,
		// pi reads ~/.agents/skills from the real home on every track: those skills are not injected again.
		KeepsOwnSkillsAllTracks: true,
		ResolveDownload:         resolvePiDownload,
		InstallSources:          piInstallSources,
		// L42: the bridge's tested minimum; the version is asked through the same per-binary cache as launches.
		MinVersion:       bridge.MinPiVersion,
		VersionedBins:    []string{"pi"},
		ProbeVersion:     func(ctx context.Context, path string) (string, error) { return piVersionOf(ctx, path, nil) },
		InstallHint:      "npm i -g @earendil-works/pi-coding-agent",
		ExtraSearchDirs:  piExtraSearchDirs,
		BinarySubdirs:    []string{"pi"},
		DefaultTrackMode: acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY,
		// The bridge writes the prior rounds into a pi session file pi opens natively (bridge/session.go relaySession).
		CustomRelayStrategy: acphostv1.HistoryRelayStrategy_HISTORY_RELAY_STRATEGY_NATIVE_IN_MEMORY,
		// pi reads AGENTS.override.md / AGENTS.md / CLAUDE.md per folder; the override wins within its folder.
		WorkspaceRuleFiles:     []string{"AGENTS.override.md", "AGENTS.md", "CLAUDE.md"},
		WorkspaceRuleFirstWins: true,
		MCPMountPrefixes:       piMCPMountPrefixes,
		ToolAssimilationRules:  piToolAssimilationRules,
		ListContextSources:     piContextSources,
		CustomizeLaunch:        customizePiLaunch,
		ListExternalSessions:   listPiSessions,
		ImportExternalSession:  importPiSession,
		ExportExternalSession:  exportPiSession,
	}
}

func main() {
	for i := 1; i < len(os.Args); i++ {
		if os.Args[i] == flagBridgePiRPC && i+1 < len(os.Args) {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := bridge.ServeStdio(ctx, bridge.OptionsFromEnv(os.Args[i+1])); err != nil {
				os.Exit(1)
			}
			return
		}
	}
	adapterkit.RunAdapterPlugin(piAdapterSpec())
}
