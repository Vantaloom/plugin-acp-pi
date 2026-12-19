// Package bridge is the ACP agent the host talks to for pi: it starts one `pi --mode rpc` per ACP session and
// translates both ways — ACP requests into pi RPC commands, pi's session events into ACP session updates, and the
// questions of the plugin's pi extension (permission, inbox, turn mode, session tools) into ACP requests to the host.
package bridge

import (
	"encoding/json"
	"os"
	"strings"
)

// Environment the adapter's launch plan sets for the bridge (main.go customizePiLaunch). pi itself reads
// PI_CODING_AGENT_DIR and the key variables models.json names; the rest is the bridge's.
const (
	EnvAgentDir    = "PI_CODING_AGENT_DIR"
	EnvProvider    = "VTL_PI_PROVIDER"     // the models.json provider pi's models are under
	EnvTrack       = "VTL_PI_TRACK"        // "gateway" | "direct"
	EnvStripNative = "VTL_PI_STRIP_NATIVE" // "1": pi's own tools are off, Vantaloom's do the work
	EnvRelayRounds = "VTL_PI_RELAY_ROUNDS" // JSON file of canonical rounds to start from (history relay / rollback)
	EnvBridgeSpec  = "VTL_PI_BRIDGE_SPEC"  // set by the bridge for the extension: the spec file it reads
	EnvMinVersion  = "VTL_PI_MIN_VERSION"  // overrides MinPiVersion (tests only)
	EnvPrefixArgs  = "VTL_PI_PREFIX_ARGS"  // JSON array: a launch alias's arguments before pi's own ("bun x pi"…)
	EnvVersion     = "VTL_PI_VERSION"      // pi's version as the adapter already probed it
)

// MinPiVersion is the oldest pi whose RPC and extension hooks the bridge relies on (turn_end / agent_before_settle
// boundaries, tool exposure in mcp.json, `+name` tool selection).
const MinPiVersion = "1.10.0"

// Options configures a bridge process.
type Options struct {
	PiPath      string
	AgentDir    string
	Provider    string
	Track       string
	StripNative bool
	RelayRounds string
	MinVersion  string
	PrefixArgs  []string
	Version     string // "" = probe it
}

// OptionsFromEnv reads the bridge's options from the environment the launch plan set.
func OptionsFromEnv(piPath string) Options {
	var prefix []string
	if raw := strings.TrimSpace(os.Getenv(EnvPrefixArgs)); raw != "" {
		_ = json.Unmarshal([]byte(raw), &prefix)
	}
	return Options{
		PrefixArgs:  prefix,
		Version:     strings.TrimSpace(os.Getenv(EnvVersion)),
		PiPath:      strings.TrimSpace(piPath),
		AgentDir:    strings.TrimSpace(os.Getenv(EnvAgentDir)),
		Provider:    strings.TrimSpace(os.Getenv(EnvProvider)),
		Track:       strings.TrimSpace(os.Getenv(EnvTrack)),
		StripNative: os.Getenv(EnvStripNative) == "1",
		RelayRounds: strings.TrimSpace(os.Getenv(EnvRelayRounds)),
		MinVersion:  firstNonEmpty(os.Getenv(EnvMinVersion), MinPiVersion),
	}
}

// ModelIDFor is the id pi knows a conversation model by. On the direct track the host hands over models as the
// conversation names them and drops a "channel::" prefix when it switches models (the convention every adapter's
// direct track follows), so models.json and every selection use the part after the first "::".
func ModelIDFor(track, id string) string {
	id = strings.TrimSpace(id)
	if strings.EqualFold(strings.TrimSpace(track), "direct") {
		if i := strings.Index(id, "::"); i >= 0 && i+2 < len(id) {
			return id[i+2:]
		}
	}
	return id
}
