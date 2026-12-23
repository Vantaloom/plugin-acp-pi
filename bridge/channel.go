package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"vantaloom.dev/sdk/go/acp"
	"vantaloom.dev/sdk/go/acp/sessiontools"
)

// The plugin's pi extension asks the bridge through pi's extension dialogs: an `input` dialog titled
// "vantaloom/<method>" whose placeholder is the JSON request; the bridge answers with JSON as the dialog's value
// ({"error": "..."} makes the extension's hook throw, which pi treats as a failed hook). Every other dialog comes from
// an extension Vantaloom did not load on purpose (only pi's built-in ones are loaded besides this one) and is
// dismissed.

const channelPrefix = "vantaloom/"

var permissionOptions = []acp.PermissionOption{
	{OptionID: "allow_once", Name: "允许", Kind: "allow_once"},
	{OptionID: "allow_always", Name: "总是允许", Kind: "allow_always"},
	{OptionID: "reject_once", Name: "拒绝", Kind: "reject_once"},
}

func (s *session) onUIRequest(req uiRequest) {
	switch req.Method {
	case "input":
		if method, ok := strings.CutPrefix(req.Title, channelPrefix); ok {
			go s.answer(req.ID, method, req.Placeholder)
			return
		}
		fallthrough
	case "select", "confirm", "editor":
		log.Printf("[acp-pi] dismissed a pi dialog Vantaloom does not answer: %s %q", req.Method, req.Title)
		_ = s.agent().cancelUI(req.ID)
	case "notify":
		if req.NotifyType == "error" || req.NotifyType == "warning" {
			log.Printf("[acp-pi] pi %s: %s", req.NotifyType, req.Message)
		}
	}
}

// answer runs one extension ask and replies. A stop of the turn cancels the asks still waiting.
func (s *session) answer(id, method, request string) {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.inflight[id] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.inflight, id)
		s.mu.Unlock()
	}()

	var (
		reply any
		err   error
	)
	switch method {
	case "permission":
		reply, err = s.askPermission(ctx, json.RawMessage(request))
	case "inbox":
		reply, err = s.takeInbox(ctx, json.RawMessage(request))
	case "turn":
		s.mu.Lock()
		reply = map[string]any{"plan": s.planTurn}
		s.mu.Unlock()
	case "tool":
		reply, err = s.runSessionTool(ctx, json.RawMessage(request))
	case "reflection":
		reply, err = s.reflectionQuestion(json.RawMessage(request))
	case "reflected":
		reply, err = s.reflectionAnswered(json.RawMessage(request))
	default:
		err = fmt.Errorf("unknown request %q", method)
	}
	if err != nil {
		reply = map[string]any{"error": err.Error()}
	}
	raw, _ := json.Marshal(reply)
	if werr := s.agent().respondUI(id, string(raw)); werr != nil {
		log.Printf("[acp-pi] answer pi's %s request: %v", method, werr)
	}
}

// askPermission turns a pi tool call into the host's permission request (the host applies the session's permission
// mode, the user's whitelist and "always allow" grants, or asks the user).
func (s *session) askPermission(ctx context.Context, raw json.RawMessage) (any, error) {
	var req struct {
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Input      json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	var args map[string]any
	_ = json.Unmarshal(req.Input, &args)
	call := acp.PermissionToolCall{
		ToolCallID: req.ToolCallID,
		Title:      toolTitle(req.ToolName, args),
		Kind:       s.toolKind(req.ToolName),
		Status:     "pending",
		RawInput:   rawOrEmpty(req.Input),
		Meta:       map[string]any{"toolName": req.ToolName},
	}
	s.mu.Lock()
	if run := s.tools[req.ToolCallID]; run != nil && run.path != "" {
		call.Locations = []acp.ToolCallLocation{{Path: run.path}}
	}
	// While the host decides, this call can be reflected on (reflection.go).
	if s.waitingPermission == nil {
		s.waitingPermission = map[string]bool{}
	}
	s.waitingPermission[req.ToolCallID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waitingPermission, req.ToolCallID)
		s.mu.Unlock()
	}()
	var res acp.RequestPermissionResult
	if err := s.b.callHost(ctx, acp.MethodSessionRequestPermission, acp.RequestPermissionParams{
		SessionID: s.id,
		ToolCall:  call,
		Options:   permissionOptions,
	}, &res); err != nil {
		if errors.Is(err, context.Canceled) {
			return map[string]any{"allow": false, "reason": "The turn was stopped."}, nil
		}
		return nil, fmt.Errorf("ask the user's permission: %w", err)
	}
	if res.Outcome.Outcome == "selected" && strings.HasPrefix(res.Outcome.OptionID, "allow") {
		return map[string]any{"allow": true}, nil
	}
	// The host's auto mode says why it rejected: the extension blocks the call with it, and pi hands it to the model as
	// the call's result (L75). A user's note, if any, follows through session/steer.
	if reason := res.RejectReason(); reason != "" {
		return map[string]any{"allow": false, "reason": reason}, nil
	}
	return map[string]any{"allow": false, "reason": "The user denied this tool call."}, nil
}

// takeInbox hands the extension what arrived for the session meanwhile (user interjections, notices, messages).
func (s *session) takeInbox(ctx context.Context, raw json.RawMessage) (any, error) {
	var req struct {
		Moment string `json:"moment"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if !s.b.clientInbox.Load() {
		return map[string]any{}, nil
	}
	s.mu.Lock()
	stopping := s.turn != nil && s.turn.stopping
	s.mu.Unlock()
	if stopping {
		return map[string]any{}, nil
	}
	var res acp.InboxTakeResult
	if err := s.b.callHost(ctx, acp.MethodVantaloomInboxTake, acp.InboxTakeParams{SessionID: s.id, Moment: req.Moment}, &res); err != nil {
		return nil, fmt.Errorf("take the inbox: %w", err)
	}
	return map[string]any{"text": res.Text}, nil
}

// runSessionTool runs one of Vantaloom's session tools the extension registered with pi.
func (s *session) runSessionTool(ctx context.Context, raw json.RawMessage) (any, error) {
	var req struct {
		Name       string          `json:"name"`
		ToolCallID string          `json:"toolCallId"`
		Params     json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	spec, ok := s.sessionTools[req.Name]
	if !ok {
		return nil, fmt.Errorf("no session tool %q", req.Name)
	}
	emit := func(update map[string]any) { s.b.emit(s.id, update) }
	out, isErr, err := spec.Execute(sessiontools.WithToolCallID(ctx, req.ToolCallID), s.id, rawOrEmpty(req.Params), emit)
	if err != nil {
		out, isErr = err.Error(), true
	}
	return map[string]any{"output": out, "isError": isErr, "endsTurn": spec.EndsTurn && !isErr}, nil
}
