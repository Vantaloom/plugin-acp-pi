package bridge

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/sessiontools"
)

// Bridge serves ACP on one connection (the host's) for any number of sessions, each with its own pi process.
type Bridge struct {
	opts Options
	peer *acp.Peer

	// What the host answers (initialize's client capabilities): form elicitations (ask_user), the inbox
	// (interjections at turn boundaries), running sub-agents for this session, or this session being a sub-agent.
	clientForms      atomic.Bool
	clientInbox      atomic.Bool
	clientSubagents  atomic.Bool
	clientSubagentOf atomic.Bool

	// planTools keeps each session's plan (update_plan works on the current plan, like the Vantaloom agent's).
	planTools *sessiontools.PlanToolProvider

	mu       sync.Mutex
	sessions map[string]*session
}

// New builds a bridge speaking ACP on (in, out).
func New(in io.Reader, out io.Writer, opts Options) *Bridge {
	b := &Bridge{
		opts:      opts,
		peer:      acp.NewPeerWithOptions(in, out, acp.PeerOptions{MaxFrameBytes: acp.DefaultMaxFrameBytes}),
		planTools: sessiontools.NewPlanToolProvider(),
		sessions:  map[string]*session{},
	}
	b.registerHandlers()
	return b
}

// ServeStdio runs the bridge on the process's stdin / stdout until the host closes them.
func ServeStdio(ctx context.Context, opts Options) error {
	b := New(os.Stdin, os.Stdout, opts)
	defer b.Close()
	return b.peer.Serve(ctx)
}

// Close stops every session's pi.
func (b *Bridge) Close() {
	b.mu.Lock()
	sessions := make([]*session, 0, len(b.sessions))
	for _, s := range b.sessions {
		sessions = append(sessions, s)
	}
	b.sessions = map[string]*session{}
	b.mu.Unlock()
	for _, s := range sessions {
		s.shutdown()
	}
}

func (b *Bridge) lookup(id string) *session {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessions[strings.TrimSpace(id)]
}

// emit sends one ACP session/update for a session.
func (b *Bridge) emit(sessionID string, update map[string]any) {
	_ = b.peer.Notify(acp.MethodSessionUpdate, map[string]any{"sessionId": sessionID, "update": update})
}

// callHost sends an ACP request to the host (permission, elicitation, inbox, sub-agents).
func (b *Bridge) callHost(ctx context.Context, method string, params, out any) error {
	return b.peer.Call(ctx, method, params, out)
}

func invalidParams(err error) *acp.RPCError {
	return &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
}

func internalError(msg string) *acp.RPCError {
	return &acp.RPCError{Code: acp.CodeInternalError, Message: msg}
}

func unknownSession(id string) *acp.RPCError {
	return &acp.RPCError{Code: acp.CodeResourceNotFound, Message: "unknown sessionId: " + id}
}

func (b *Bridge) registerHandlers() {
	b.peer.Handle(acp.MethodInitialize, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.InitializeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		b.clientForms.Store(acp.ClientSupportsFormElicitation(p.ClientCapabilities))
		b.clientInbox.Store(acp.ClientSupportsInbox(p.ClientCapabilities))
		b.clientSubagents.Store(acp.ClientSupportsSubagents(p.ClientCapabilities))
		b.clientSubagentOf.Store(acp.ClientIsSubagentHost(p.ClientCapabilities))
		caps := &acp.AgentCapabilities{
			PromptCapabilities: &acp.PromptCapabilities{Image: true, EmbeddedContext: true},
			// pi connects the host's MCP itself, over streamable HTTP.
			McpCapabilities:     &acp.McpCapabilities{HTTP: true},
			SessionCapabilities: map[string]any{
				"close":    map[string]any{},
				"rollback": map[string]any{},
			},
			// A rejected permission's reason becomes the blocked call's result (channel.go askPermission); danger
			// reflection is native (reflection.go): the legacy tag question, no 「裁决」 tool needed.
			Meta: acp.WithEffortCapabilities(
				acp.DangerReflectionCaps(map[string]any{acp.AgentMetaPermissionRejectReason: true}, false),
				"effort",
				true,
			),
		}
		return acp.InitializeResult{
			ProtocolVersion:   acp.V1ProtocolVersion(),
			AgentInfo:         acp.PeerInfo{Name: "pi-rpc-bridge", Title: "pi", Version: "3.1.0"},
			AgentCapabilities: caps,
			Capabilities:      caps,
		}, nil
	})

	b.peer.Handle(acp.MethodSessionNew, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionNewParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s, err := b.newSession(ctx, p)
		if err != nil {
			return nil, internalError(err.Error())
		}
		return acp.SessionNewResult{SessionID: s.id}, nil
	})

	b.peer.Handle(acp.MethodSessionSetMode, func(_ context.Context, raw json.RawMessage) (any, error) {
		// Permission modes are applied by the host to the permission requests the bridge sends; nothing to do here.
		var p acp.SessionSetModeParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		if b.lookup(p.SessionID) == nil {
			return nil, unknownSession(p.SessionID)
		}
		return map[string]any{}, nil
	})

	b.peer.Handle(acp.MethodSessionSetConfig, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSetConfigOptionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		val, _ := p.Value.(string)
		switch strings.ToLower(strings.TrimSpace(p.ConfigID)) {
		case "model":
			if err := s.setModel(ctx, val); err != nil {
				return nil, internalError(err.Error())
			}
		case "effort", "reasoning_effort":
			if err := s.setEffort(ctx, val); err != nil {
				return nil, internalError(err.Error())
			}
		default:
			return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "unsupported configId " + p.ConfigID}
		}
		return map[string]any{}, nil
	})

	b.peer.Handle(acp.MethodSessionPrompt, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionPromptParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		return s.prompt(ctx, p)
	})

	b.peer.Handle(acp.MethodSessionSteer, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionSteerParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		return acp.SessionSteerResult{Steered: s.steer(ctx, p.Prompt)}, nil
	})

	b.peer.OnNotify(acp.MethodSessionCancel, func(_ context.Context, raw json.RawMessage) {
		var p acp.SessionCancelParams
		if json.Unmarshal(raw, &p) == nil {
			if s := b.lookup(p.SessionID); s != nil {
				s.cancel()
			}
		}
	})
	b.peer.Handle(acp.MethodSessionCancel, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCancelParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		s.cancel()
		return map[string]any{}, nil
	})

	b.peer.Handle(methodSessionRollback, b.handleSessionRollback)

	b.peer.Handle(acp.MethodSessionClose, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCloseParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		b.mu.Lock()
		s := b.sessions[strings.TrimSpace(p.SessionID)]
		delete(b.sessions, strings.TrimSpace(p.SessionID))
		b.mu.Unlock()
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		s.shutdown()
		return map[string]any{}, nil
	})

	b.peer.Handle(acp.MethodSessionCompact, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionCompactParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		return s.compact(ctx, p.Instructions)
	})

	b.peer.Handle(acp.MethodVantaloomDangerReflection, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var p acp.DangerReflectionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return acp.DangerReflectionResult{Unsupported: "unknown session"}, nil
		}
		return s.reflect(ctx, p), nil
	})

	b.peer.Handle(acp.MethodVantaloomSessionInspect, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.SessionInspectParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, invalidParams(err)
		}
		s := b.lookup(p.SessionID)
		if s == nil {
			return nil, unknownSession(p.SessionID)
		}
		return s.inspect(), nil
	})
}
