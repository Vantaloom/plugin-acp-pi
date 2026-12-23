package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"vantaloom.dev/plugins/acp-pi/sessions"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/sessiontools"
)

// session is one ACP session: one pi process and what the bridge tracks of it.
type session struct {
	b       *Bridge
	id      string
	cwd     string
	launch  piSpec // how pi is started, without the session to open
	startMu sync.Mutex

	appendPrompt string
	nativeTools  []string // pi's own tools this pi was started with ("" when stripped)
	sessionTools map[string]sessiontools.SessionToolSpec
	version      string

	mu            sync.Mutex
	pi            *piProc
	sessionFile   string // pi's own file of this session
	answered      bool   // pi has a finished answer, so the file must exist
	closed        bool
	modelID       string
	effort        string
	defaultEffort string
	contextWindow uint64
	lastUsed      uint64
	turn          *turn
	planTurn      bool
	tools         map[string]*toolRun
	inflight      map[string]context.CancelFunc // extension asks being answered, by request id
	commands      []acp.AvailableCommand
	// Danger reflection (reflection.go): the extension's reflection command is loaded; the tool calls whose permission
	// the host is deciding right now; the one reflection running; completedTurns > 0 allows L82 post-turn reflection.
	reflectCommand    bool
	waitingPermission map[string]bool
	completedTurns    uint64
	reflection        *pendingReflection
	reflectionSeq     uint64
	// Where the rounds began (rollback.go), and the newest pi entry seen so far.
	rounds      []roundStart
	entryCursor string
	// The summary of the newest compaction as it was reported, for the /compact request that asked for it.
	compactionSummary string
}

// toolRun is a tool call pi is executing.
type toolRun struct {
	name      string
	args      json.RawMessage
	path      string // absolute path of the file a read / edit / write works on
	oldText   *string
	started   time.Time
	lastFlush time.Time
}

// files the bridge writes into the throwaway pi config folder.
const (
	extensionFile = "vantaloom-bridge.mjs"
	specFile      = "vantaloom-bridge.json"
	appendFile    = "vantaloom-append.md"
	mcpFile       = "mcp.json"
	sessionsDir   = "sessions"
	hostMCPName   = "vantaloom"
	// stopGrace is how long pi gets to end in order before it is killed.
	stopGrace = 3 * time.Second
	// mcpHeaderEnv names the environment variables carrying the host MCP's request headers (values never on disk).
	mcpHeaderEnv = "VTL_PI_MCP_HEADER_"
)

// pi's own tools: the ones that only read are kept for a /plan turn; the ones that change things ask first.
var (
	piReadOnlyTools = []string{"read", "grep", "find", "ls"}
	piGatedTools    = []string{"edit", "write", "bash", "powershell"}
)

func (b *Bridge) newSession(ctx context.Context, p acp.SessionNewParams) (*session, error) {
	opts := b.opts
	if opts.PiPath == "" {
		return nil, errors.New("no pi executable given to the bridge")
	}
	if opts.AgentDir == "" {
		return nil, fmt.Errorf("%s is not set: the launch plan gives every pi its own config folder", EnvAgentDir)
	}
	cwd := strings.TrimSpace(p.Cwd)
	if cwd == "" {
		return nil, errors.New("session/new without a working folder")
	}
	version := opts.Version
	if version == "" {
		v, err := ProbeVersion(ctx, opts.PiPath, opts.PrefixArgs)
		if err != nil {
			return nil, err
		}
		version = v
	}
	if !VersionAtLeast(version, opts.MinVersion) {
		return nil, fmt.Errorf("pi %s 太旧，至少需要 %s：请在 pi 的设置页重新安装（更新）", version, opts.MinVersion)
	}

	var err error
	s := &session{b: b, cwd: cwd, version: version, tools: map[string]*toolRun{}, inflight: map[string]context.CancelFunc{},
		waitingPermission: map[string]bool{}}
	env := append(os.Environ(), "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1")

	mcpEnv, err := writeMCPConfig(opts.AgentDir, p.McpServers)
	if err != nil {
		return nil, err
	}
	env = append(env, mcpEnv...)

	s.sessionTools = b.sessionTools()
	specPath, err := writeBridgeSpec(opts.AgentDir, s.sessionTools)
	if err != nil {
		return nil, err
	}
	env = append(env, EnvBridgeSpec+"="+specPath)
	extPath, err := writeExtension(opts.AgentDir)
	if err != nil {
		return nil, err
	}

	args := []string{"--mode", "rpc", "--offline", "--session-dir", filepath.Join(opts.AgentDir, sessionsDir), "-e", extPath}
	if p.SystemPrompt != nil && strings.TrimSpace(p.SystemPrompt.Content) != "" {
		s.appendPrompt = p.SystemPrompt.Content
		path := filepath.Join(opts.AgentDir, appendFile)
		if err := os.WriteFile(path, []byte(s.appendPrompt), 0o600); err != nil {
			return nil, fmt.Errorf("write the appended system prompt: %w", err)
		}
		args = append(args, "--append-system-prompt", path)
	}
	if opts.StripNative {
		args = append(args, "--no-builtin-tools")
	} else {
		// pi turns on read / bash / edit / write by default; its own search tools too, so every job has one tool.
		args = append(args, "--tools", "+grep,+find,+ls")
		s.nativeTools = []string{"read", "bash", "edit", "write", "grep", "find", "ls"}
	}
	relayed := ""
	if opts.RelayRounds != "" {
		if relayed, err = relaySession(opts.AgentDir, opts.RelayRounds, cwd, opts.Provider); err != nil {
			return nil, err
		}
	}
	s.launch = piSpec{Path: opts.PiPath, Args: append(slices.Clone(opts.PrefixArgs), args...), Dir: cwd, Env: env}
	state, err := s.startAgent(ctx, relayed)
	if err != nil {
		return nil, err
	}
	s.id = state.SessionID
	s.defaultEffort = strings.ToLower(strings.TrimSpace(state.ThinkingLevel))
	if state.Model != nil {
		s.modelID, s.contextWindow = state.Model.ID, state.Model.ContextWindow
	}
	b.mu.Lock()
	b.sessions[s.id] = s
	b.mu.Unlock()

	if v, _ := p.Meta["modelId"].(string); strings.TrimSpace(v) != "" {
		if err := s.setModel(ctx, v); err != nil {
			b.dropSession(s)
			return nil, err
		}
	}
	if v, _ := p.Meta["effort"].(string); strings.TrimSpace(v) != "" {
		if err := s.setEffort(ctx, v); err != nil {
			b.dropSession(s)
			return nil, err
		}
	}
	s.announceCommands(ctx)
	return s, nil
}

func (b *Bridge) dropSession(s *session) {
	b.mu.Lock()
	delete(b.sessions, s.id)
	b.mu.Unlock()
	s.shutdown()
}

// shutdown ends the session's pi (orderly, then by force) and fails a turn still waiting.
func (s *session) shutdown() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.startMu.Lock() // a restart under way ends first
	defer s.startMu.Unlock()
	if pi := s.agent(); pi != nil {
		pi.stop(stopGrace)
	}
}

// setModel switches pi to one of the models the launch plan wrote into models.json.
func (s *session) setModel(ctx context.Context, id string) error {
	id = ModelIDFor(s.b.opts.Track, id)
	if id == "" || id == "default" {
		return nil
	}
	s.mu.Lock()
	same := id == s.modelID
	s.mu.Unlock()
	if same {
		return nil
	}
	pi, err := s.liveAgent(ctx)
	if err != nil {
		return err
	}
	return s.applyModel(ctx, pi, id)
}

func (s *session) applyModel(ctx context.Context, pi *piProc, id string) error {
	raw, err := pi.call(ctx, map[string]any{"type": "set_model", "provider": s.b.opts.Provider, "modelId": id})
	if err != nil {
		return err
	}
	var m struct {
		ID            string `json:"id"`
		ContextWindow uint64 `json:"contextWindow"`
	}
	_ = json.Unmarshal(raw, &m)
	s.mu.Lock()
	s.modelID = firstNonEmpty(m.ID, id)
	s.contextWindow = m.ContextWindow
	s.mu.Unlock()
	return nil
}

// setEffort sets pi's thinking level from the host's effort: the gateway's effort names are pi's level names
// (the launch plan mapped every model's levels onto them); "none" is pi's "off".
func (s *session) setEffort(ctx context.Context, effort string) error {
	level := strings.ToLower(strings.TrimSpace(effort))
	resetToDefault := false
	switch level {
	case "", "default":
		resetToDefault = true
	case "none", "disabled":
		level = "off"
	}
	s.mu.Lock()
	cur := s.effort
	def := s.defaultEffort
	s.mu.Unlock()
	if level == cur || (resetToDefault && cur == "") {
		return nil
	}
	pi, err := s.liveAgent(ctx)
	if err != nil {
		return err
	}
	if resetToDefault {
		target := def
		if target == "" {
			target = "medium"
		}
		if _, err := pi.call(ctx, map[string]any{"type": "set_thinking_level", "level": target}); err != nil {
			return err
		}
		s.mu.Lock()
		s.effort = ""
		s.mu.Unlock()
		return nil
	}
	if _, err := pi.call(ctx, map[string]any{"type": "set_thinking_level", "level": level}); err != nil {
		return err
	}
	s.mu.Lock()
	s.effort = level
	s.mu.Unlock()
	return nil
}

// relaySession turns the launch plan's prior rounds into a pi session file pi opens with --session, so the earlier
// conversation (another agent's, or this one's before a restart or rollback) is pi's own history.
func relaySession(agentDir, roundsFile, cwd, provider string) (string, error) {
	raw, err := os.ReadFile(roundsFile)
	_ = os.Remove(roundsFile)
	if err != nil {
		return "", fmt.Errorf("read the prior rounds: %w", err)
	}
	rounds, err := DecodeRounds(raw)
	if err != nil {
		return "", err
	}
	syn := sessions.Synthesis{Cwd: cwd, Rounds: rounds, Created: time.Now(), Provider: provider}
	id := sessions.NewSessionID()
	syn.ID = id
	path := filepath.Join(agentDir, sessionsDir, sessions.SessionFileName(syn.Created, id))
	if _, _, err := syn.WriteFile(path); err != nil {
		return "", fmt.Errorf("write the relayed session: %w", err)
	}
	return path, nil
}

// EncodeRounds / DecodeRounds are the prior-rounds file the launch plan hands the bridge (a JSON array of rounds).
func EncodeRounds(rounds []*acphostv1.CanonicalRound) ([]byte, error) {
	items := make([]json.RawMessage, 0, len(rounds))
	for _, r := range rounds {
		raw, err := protojson.Marshal(r)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	return json.Marshal(items)
}

func DecodeRounds(raw []byte) ([]*acphostv1.CanonicalRound, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("parse the prior rounds: %w", err)
	}
	out := make([]*acphostv1.CanonicalRound, 0, len(items))
	for _, it := range items {
		r := &acphostv1.CanonicalRound{}
		if err := protojson.Unmarshal(it, r); err != nil {
			return nil, fmt.Errorf("parse a prior round: %w", err)
		}
		out = append(out, r)
	}
	return out, nil
}
