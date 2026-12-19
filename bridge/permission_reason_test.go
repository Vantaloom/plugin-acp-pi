package bridge

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"vantaloom.dev/sdk/go/acp"
)

// L75: pi's extension blocks a rejected tool call with a reason, and pi hands that reason to the model as the call's
// result — so the host's auto-mode wording goes there verbatim; the request names pi's tool in _meta.toolName.
func TestHostRejectReasonBlocksTheCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bIn, hostOut := io.Pipe()
	hostIn, bOut := io.Pipe()
	defer hostOut.Close()
	defer bOut.Close()
	b := New(bIn, bOut, Options{})
	go func() { _ = b.peer.Serve(ctx) }()

	host := acp.NewPeer(hostIn, hostOut)
	const reason = "[REFUSED] 系统级破坏性命令被硬拒绝。"
	var name any
	host.Handle(acp.MethodSessionRequestPermission, func(_ context.Context, raw json.RawMessage) (any, error) {
		var p acp.RequestPermissionParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		name = p.ToolCall.Meta["toolName"]
		return acp.RejectWithReason("reject_once", reason), nil
	})
	go func() { _ = host.Serve(ctx) }()

	s := &session{b: b, id: "s1", tools: map[string]*toolRun{}}
	reply, err := s.askPermission(ctx, json.RawMessage(`{"toolCallId":"call_1","toolName":"bash","input":{"command":"rm -rf /"}}`))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reply.(map[string]any)
	if got["allow"] != false || got["reason"] != reason || name != "bash" {
		t.Fatalf("reply = %+v, toolName = %v", got, name)
	}
}
