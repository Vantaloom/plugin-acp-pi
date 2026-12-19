package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp"
)

// A turn with pi's own tools: every tool that changes something asks the host first; the flow gets the calls with
// their output and diffs, the reply streams, the measured usage arrives with the model's window.
func TestE2EToolsPermissionsDiffsAndUsage(t *testing.T) {
	e := startE2E(t, e2eConfig{},
		fakeReply{tools: []fakeToolCall{{"bash", map[string]any{"command": "echo hi-from-bash"}}}},
		fakeReply{tools: []fakeToolCall{{"edit", map[string]any{"path": "a.txt", "edits": []any{map[string]any{"oldText": "alpha", "newText": "omega"}}}}}},
		fakeReply{tools: []fakeToolCall{{"write", map[string]any{"path": "b.txt", "content": "fresh\n"}}}},
		fakeReply{thinking: "all good", text: "all done"},
	)
	if err := os.WriteFile(filepath.Join(e.workDir, "a.txt"), []byte("alpha\nbeta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stop, err := e.prompt("do the work", nil)
	if err != nil || stop != "end_turn" {
		t.Fatalf("prompt: %q %v\n%s", stop, err, e.host.dump())
	}
	bash := e.host.waitUpdate(toolUpdate("bash", "completed"), "bash completed")
	if !strings.Contains(requestText(bash), "hi-from-bash") {
		t.Fatalf("bash output missing: %v", bash)
	}
	edit := e.host.waitUpdate(toolUpdate("edit", "completed"), "edit completed")
	content, _ := edit["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "diff" || !strings.Contains(requestText(edit), "+omega") {
		t.Fatalf("edit diff: %v", edit)
	}
	write := e.host.waitUpdate(toolUpdate("write", "completed"), "write completed")
	wc := write["content"].([]any)[0].(map[string]any)
	if wc["type"] != "diff" || wc["newText"] != "fresh\n" || wc["oldText"] != nil {
		t.Fatalf("write diff: %v", write)
	}
	if got, _ := os.ReadFile(filepath.Join(e.workDir, "a.txt")); !strings.Contains(string(got), "omega") {
		t.Fatalf("a.txt not edited: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(e.workDir, "b.txt")); string(got) != "fresh\n" {
		t.Fatalf("b.txt not written: %q", got)
	}
	var kinds []string
	for _, p := range e.host.permissions {
		kinds = append(kinds, p.ToolCall.Kind)
	}
	if strings.Join(kinds, ",") != "execute,edit,edit" {
		t.Fatalf("permission requests: %v", kinds)
	}
	if txt := agentText(e.host); txt != "all done" {
		t.Fatalf("reply %q", txt)
	}
	if len(e.host.all(kindIs("agent_thought_chunk"))) == 0 {
		t.Fatal("thinking did not stream")
	}
	u := e.host.waitUpdate(kindIs("usage_update"), "usage")
	if u["used"].(float64) != 1234 || u["size"].(float64) != 64000 {
		t.Fatalf("usage %v", u)
	}
	first := requestText(e.llm.request(0))
	if !strings.Contains(first, "VANTALOOM-APPENDED-CONTRACT") {
		t.Fatal("the appended contract is not in the system prompt")
	}
	for _, want := range []string{"read", "bash", "edit", "write", "grep", "find", "ls", "update_plan"} {
		if !slices.Contains(requestTools(e.llm.request(0)), want) {
			t.Fatalf("tool %s not offered: %v", want, requestTools(e.llm.request(0)))
		}
	}
}

// A denied call does not run; pi gets the denial as the tool's result and carries on.
func TestE2EDeniedToolDoesNotRun(t *testing.T) {
	e := startE2E(t, e2eConfig{},
		fakeReply{tools: []fakeToolCall{{"write", map[string]any{"path": "nope.txt", "content": "x"}}}},
		fakeReply{text: "understood"},
	)
	e.host.allow = func(acp.RequestPermissionParams) bool { return false }
	if stop, err := e.prompt("write it", nil); err != nil || stop != "end_turn" {
		t.Fatalf("prompt: %q %v", stop, err)
	}
	e.host.waitUpdate(toolUpdate("write", "failed"), "write failed")
	if _, err := os.Stat(filepath.Join(e.workDir, "nope.txt")); err == nil {
		t.Fatal("a denied write ran")
	}
	if !strings.Contains(requestText(e.llm.request(1)), "The user denied this tool call") {
		t.Fatalf("denial not given to the model: %s", requestText(e.llm.request(1)))
	}
}

// What the user sends during a turn reaches pi at the next boundary (after a step's tools, or as it would stop),
// in the same turn.
func TestE2EInboxAtStepAndEnd(t *testing.T) {
	e := startE2E(t, e2eConfig{},
		fakeReply{tools: []fakeToolCall{{"ls", map[string]any{}}}},
		fakeReply{text: "first answer"},
		fakeReply{text: "second answer"},
	)
	e.host.inbox["step"] = []string{"INTERJECTION-AT-STEP"}
	e.host.inbox["end"] = []string{"INTERJECTION-AT-END"}
	if stop, err := e.prompt("look around", nil); err != nil || stop != "end_turn" {
		t.Fatalf("prompt: %q %v", stop, err)
	}
	if !strings.Contains(requestText(e.llm.request(1)), "INTERJECTION-AT-STEP") {
		t.Fatal("the step interjection did not reach the next request")
	}
	if e.llm.count() != 3 || !strings.Contains(requestText(e.llm.request(2)), "INTERJECTION-AT-END") {
		t.Fatalf("the end interjection did not continue the turn (%d requests)", e.llm.count())
	}
	if got := agentText(e.host); got != "first answersecond answer" {
		t.Fatalf("replies %q", got)
	}
}

// Stopping during a command ends the turn as cancelled at once, and the command's processes are gone — also the
// ones a shell lost track of (Git Bash on Windows).
func TestE2EStopDuringCommand(t *testing.T) {
	marker := "late-marker.txt"
	e := startE2E(t, e2eConfig{},
		fakeReply{tools: []fakeToolCall{{"bash", map[string]any{"command": "bash -c 'sleep 4; echo late > " + marker + "'"}}}},
		fakeReply{text: "after stop"},
	)
	done := make(chan string, 1)
	go func() {
		stop, _ := e.prompt("run it", nil)
		done <- stop
	}()
	e.host.waitUpdate(toolUpdate("bash", "in_progress"), "bash running")
	time.Sleep(1500 * time.Millisecond)
	logs := captureBridgeLog(t)
	// The host sends its stop more than once (a notice, then the request): the turn is stopped once, without a
	// second kill racing the first over processes still exiting.
	_ = e.host.peer.Notify(acp.MethodSessionCancel, acp.SessionCancelParams{SessionID: e.session})
	if err := e.call(acp.MethodSessionCancel, acp.SessionCancelParams{SessionID: e.session}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case stop := <-done:
		if stop != "cancelled" {
			t.Fatalf("stop reason %q", stop)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the turn did not end after the stop")
	}
	time.Sleep(6 * time.Second)
	if _, err := os.Stat(filepath.Join(e.workDir, marker)); err == nil {
		t.Fatalf("the stopped command's process kept running and wrote %s (%s)", marker, runtime.GOOS)
	}
	if out := logs.String(); strings.Contains(out, "end the stopped commands' processes") || strings.Contains(out, "abort:") {
		t.Fatalf("the stop logged a failure:\n%s", out)
	}
	// The session takes the next prompt normally.
	if stop, err := e.prompt("again", nil); err != nil || stop != "end_turn" {
		t.Fatalf("after the stop: %q %v", stop, err)
	}
}

// A /plan turn offers only tools that read, with the plan directive after the message; the next turn has them all.
func TestE2EPlanTurnIsReadOnly(t *testing.T) {
	e := startE2E(t, e2eConfig{}, fakeReply{text: "the plan"}, fakeReply{text: "doing it"})
	if stop, err := e.prompt("refactor x", map[string]any{acp.MetaTurnMode: acp.TurnModePlan}); err != nil || stop != "end_turn" {
		t.Fatalf("plan prompt: %q %v", stop, err)
	}
	plan := e.llm.request(0)
	tools := requestTools(plan)
	for _, banned := range []string{"bash", "edit", "write"} {
		if slices.Contains(tools, banned) {
			t.Fatalf("plan turn offers %s: %v", banned, tools)
		}
	}
	if !slices.Contains(tools, "read") || !slices.Contains(tools, "update_plan") {
		t.Fatalf("plan turn lacks read / update_plan: %v", tools)
	}
	if !strings.Contains(requestText(plan), "this turn is plan mode") {
		t.Fatal("no plan directive")
	}
	if stop, err := e.prompt("go ahead", nil); err != nil || stop != "end_turn" {
		t.Fatalf("next prompt: %q %v", stop, err)
	}
	if !slices.Contains(requestTools(e.llm.request(1)), "bash") {
		t.Fatalf("tools not restored: %v", requestTools(e.llm.request(1)))
	}
}

// Vantaloom's session tools run in the bridge: the plan is published, a question goes to the host's form.
func TestE2ESessionTools(t *testing.T) {
	e := startE2E(t, e2eConfig{},
		fakeReply{tools: []fakeToolCall{{"update_plan", map[string]any{"action": "set", "entries": []any{map[string]any{"content": "step one", "status": "in_progress"}}}}}},
		fakeReply{tools: []fakeToolCall{{"ask_user", map[string]any{"questions": []any{map[string]any{"question": "Which?", "options": []any{map[string]any{"label": "A"}, map[string]any{"label": "B"}}}}}}}},
		fakeReply{text: "ok"},
	)
	e.host.elicit = func(p acp.ElicitationCreateParams) acp.ElicitationCreateResult {
		return acp.ElicitationCreateResult{Action: "accept", Content: json.RawMessage(`{"answers":[{"id":"q1","answer":"B"}]}`)}
	}
	if stop, err := e.prompt("plan and ask", nil); err != nil || stop != "end_turn" {
		t.Fatalf("prompt: %q %v", stop, err)
	}
	plan := e.host.waitUpdate(kindIs("plan"), "plan update")
	if !strings.Contains(requestText(plan), "step one") {
		t.Fatalf("plan %v", plan)
	}
	if !strings.Contains(requestText(e.llm.request(2)), `answered`) {
		t.Fatalf("ask_user result not given back: %s", requestText(e.llm.request(2)))
	}
	if len(e.host.permissions) != 0 {
		t.Fatalf("session tools asked for permission: %v", e.host.permissions)
	}
}

// Manual compaction: pi summarizes, the flow gets a running then completed compaction with the summary.
func TestE2ECompaction(t *testing.T) {
	e := startE2E(t, e2eConfig{settings: map[string]any{"compaction": map[string]any{"keepRecentTokens": 1}}},
		fakeReply{text: "one"}, fakeReply{text: "two"}, fakeReply{text: "SUMMARY-OF-EVERYTHING"}, fakeReply{text: "three"},
	)
	for _, p := range []string{"first", "second"} {
		if stop, err := e.prompt(p, nil); err != nil || stop != "end_turn" {
			t.Fatalf("prompt %s: %q %v", p, stop, err)
		}
	}
	var res acp.SessionCompactResult
	if err := e.call(acp.MethodSessionCompact, acp.SessionCompactParams{SessionID: e.session, Instructions: "keep names"}, &res); err != nil || !res.Compacted {
		t.Fatalf("compact: %+v %v\n%s", res, err, e.host.dump())
	}
	e.host.waitUpdate(func(u map[string]any) bool {
		return u["sessionUpdate"] == "context_compaction" && u["status"] == "in_progress"
	}, "compaction running")
	done := e.host.waitUpdate(func(u map[string]any) bool {
		return u["sessionUpdate"] == "context_compaction" && u["status"] == "completed"
	}, "compaction done")
	if !strings.Contains(requestText(done), "SUMMARY-OF-EVERYTHING") {
		t.Fatalf("summary missing: %v", done)
	}
	if !strings.Contains(res.SummaryMessage, "SUMMARY-OF-EVERYTHING") {
		t.Fatalf("summary missing from session/compact result: %+v", res)
	}
	if !strings.Contains(requestText(e.llm.request(2)), "keep names") {
		t.Fatal("compaction instructions not passed")
	}
	if stop, err := e.prompt("third", nil); err != nil || stop != "end_turn" {
		t.Fatalf("after compaction: %q %v", stop, err)
	}
}

// Prior rounds become pi's own history; the model and effort follow the host's settings.
func TestE2ERelayModelAndEffort(t *testing.T) {
	relay, err := EncodeRounds([]*acphostv1.CanonicalRound{{RoundId: "r1", Items: []*acphostv1.CanonicalTurnItem{
		{Kind: "user", Text: "EARLIER-QUESTION"},
		{Kind: "tool", CallId: "x1", ToolName: "Bash", ArgumentsJson: `{"command":"ls"}`, OutputText: "EARLIER-OUTPUT"},
		{Kind: "assistant", Text: "EARLIER-ANSWER"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	e := startE2E(t, e2eConfig{relay: relay, extraModels: []map[string]any{{"id": "thinker", "reasoning": true, "input": []string{"text"},
		"thinkingLevelMap": map[string]any{"minimal": nil, "low": "low", "medium": "medium", "high": "high"}}}},
		fakeReply{text: "continuing"}, fakeReply{text: "thinking hard"},
	)
	if stop, err := e.prompt("and now?", nil); err != nil || stop != "end_turn" {
		t.Fatalf("prompt: %q %v", stop, err)
	}
	first := requestText(e.llm.request(0))
	for _, want := range []string{"EARLIER-QUESTION", "EARLIER-OUTPUT", "EARLIER-ANSWER", "and now?"} {
		if !strings.Contains(first, want) {
			t.Fatalf("relayed history lacks %s: %s", want, first)
		}
	}
	if err := e.call(acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{SessionID: e.session, ConfigID: "model", Value: "thinker"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.call(acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{SessionID: e.session, ConfigID: "effort", Value: "high"}, nil); err != nil {
		t.Fatal(err)
	}
	if stop, err := e.prompt("think", nil); err != nil || stop != "end_turn" {
		t.Fatalf("prompt 2: %q %v", stop, err)
	}
	second := e.llm.request(1)
	if second["model"] != "thinker" || second["reasoning_effort"] != "high" {
		t.Fatalf("model / effort not applied: model=%v effort=%v", second["model"], second["reasoning_effort"])
	}
}

// A model request that keeps failing ends the turn as an error with the provider's reason.
func TestE2EModelFailureIsReported(t *testing.T) {
	e := startE2E(t, e2eConfig{settings: map[string]any{"retry": map[string]any{"enabled": false}}},
		fakeReply{status: 400}, fakeReply{status: 400}, fakeReply{status: 400}, fakeReply{status: 400})
	_, err := e.prompt("hello", nil)
	if err == nil || !strings.Contains(err.Error(), "scripted failure") {
		t.Fatalf("want the provider's error, got %v", err)
	}
}

// The commands pi reports (prompt templates here) are announced with the bridge's own; inspect shows what pi got.
func TestE2ECommandsAndInspect(t *testing.T) {
	e := startE2E(t, e2eConfig{}, fakeReply{text: "hi"})
	cmds := e.host.waitUpdate(kindIs("available_commands_update"), "commands")
	raw := requestText(cmds)
	if !strings.Contains(raw, `"plan"`) || !strings.Contains(raw, `"compact"`) || strings.Contains(raw, `"llama"`) {
		t.Fatalf("commands %s", raw)
	}
	if _, err := e.prompt("hi", nil); err != nil {
		t.Fatal(err)
	}
	var res acp.SessionInspectResult
	if err := e.call(acp.MethodVantaloomSessionInspect, acp.SessionInspectParams{SessionID: e.session}, &res); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	if !slices.Contains(names, "bash") || !slices.Contains(names, "update_plan") || len(res.Prompt) != 2 || !strings.Contains(res.Prompt[1].Text, "VANTALOOM-APPENDED-CONTRACT") {
		t.Fatalf("inspect %+v", res)
	}
}

// Stripped: pi's own tools are off; with no Vantaloom mount in this test only the session tools remain.
func TestE2EStripNative(t *testing.T) {
	e := startE2E(t, e2eConfig{strip: true}, fakeReply{text: "ok"})
	if _, err := e.prompt("hi", nil); err != nil {
		t.Fatal(err)
	}
	tools := requestTools(e.llm.request(0))
	if slices.Contains(tools, "bash") || slices.Contains(tools, "read") || !slices.Contains(tools, "update_plan") {
		t.Fatalf("stripped tools %v", tools)
	}
}

// pi exiting under a running turn fails it with pi's own last words instead of hanging.
func TestE2EPiExitFailsTheTurn(t *testing.T) {
	hold := make(chan struct{})
	e := startE2E(t, e2eConfig{}, fakeReply{hold: hold})
	defer close(hold)
	done := make(chan error, 1)
	go func() {
		_, err := e.prompt("hang", nil)
		done <- err
	}()
	_ = e.llm.request(0)
	s := e.bridge.lookup(e.session)
	_ = s.pi.mp.KillTree()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "pi exited") {
			t.Fatalf("want a pi-exited error, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the turn hung after pi exited")
	}
}
