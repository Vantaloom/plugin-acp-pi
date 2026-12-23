package bridge

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"

	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
)

// What a model service does wrong in the middle of a round: pi retries what can be retried, says what went wrong
// otherwise, and the next round goes on from the work already done either way.
func TestE2EModelServiceFaults(t *testing.T) {
	const gatewayCut = "stream_interrupted: upstream SSE stream disconnected mid-output: unexpected EOF"
	const tooLong = "This model's maximum context length is 64000 tokens. However, your messages resulted in 70000 tokens."
	for name, c := range map[string]struct {
		faults []fakeReply
		want   string // part of the error; "" = the round comes through
	}{
		"cut once":           {faults: []fakeReply{{text: "half an answer", cut: true}}},
		"429 once":           {faults: []fakeReply{{status: 429}}},
		"503 twice":          {faults: []fakeReply{{status: 503}, {status: 503}}},
		"always 503":         {faults: slices.Repeat([]fakeReply{{status: 503}}, 40), want: "scripted failure 503"},
		"always cut":         {faults: slices.Repeat([]fakeReply{{text: "half an answer", cut: true}}, 40), want: "connection was closed"},
		"context too big":    {faults: []fakeReply{{status: 400, failure: tooLong}}},
		"empty answer":       {faults: []fakeReply{{}}},
		"gateway cut":        {faults: []fakeReply{{text: "half an answer", broken: gatewayCut}, {text: "half an answer", broken: gatewayCut}}},
		"always gateway cut": {faults: slices.Repeat([]fakeReply{{text: "half an answer", broken: gatewayCut}}, 40), want: "disconnected mid-output"},
	} {
		t.Run(name, func(t *testing.T) {
			e := startE2E(t, e2eConfig{settings: map[string]any{"retry": map[string]any{"baseDelayMs": 10}}})
			task := &longTask{}
			e.llm.setRespond(task.respond)
			steps := e.reads(5)
			task.steps = append(append(steps[:4:4], c.faults...), steps[4])
			err := e.round("r1", "read every part ALPHA")
			t.Logf("%v after %d requests; retries reported: %d", err, e.llm.count(), len(e.host.all(kindIs("api_retry"))))
			if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want %q, got %v\n%s", c.want, err, e.host.dump())
			}
			if got := requestText(e.llm.last()); err == nil && !strings.Contains(got, "file 5 line 5") {
				t.Fatalf("the round ended before its work was done")
			}
			task.steps = nil
			e.mustRound("r2", "go on BETA")
			got := requestText(e.llm.last())
			if !strings.Contains(got, "BETA") || !(strings.Contains(got, "ALPHA") && strings.Contains(got, "file 4 line 5") || strings.Contains(got, summaryMark)) {
				t.Fatalf("the work before the fault is gone: %s", shortText(got, 1500))
			}
		})
	}
}

// The summary cannot be made: the round says so or goes on, but does not lose the conversation.
func TestE2ECompactionFails(t *testing.T) {
	e := startE2E(t, e2eConfig{settings: map[string]any{"retry": map[string]any{"baseDelayMs": 10}}})
	task := &longTask{}
	e.llm.setRespond(func(req map[string]any) fakeReply {
		if len(requestTools(req)) == 0 {
			return fakeReply{status: 400}
		}
		return task.respond(req)
	})
	task.steps = e.reads(7)
	err := e.round("r1", "read every part ALPHA")
	failed := e.host.all(func(u map[string]any) bool {
		return u["sessionUpdate"] == "context_compaction" && u["status"] == "failed"
	})
	t.Logf("%v after %d requests, %d failed compactions: %v", err, e.llm.count(), len(failed), failed)
	if len(failed) == 0 || !strings.Contains(requestText(failed[0]), "scripted failure 400") {
		t.Fatalf("the failed compaction does not say why: %v", failed)
	}
	e.llm.setRespond(task.respond)
	e.mustRound("r2", "go on BETA")
	if got := requestText(e.llm.last()); !strings.Contains(got, summaryMark) || !strings.Contains(got, "BETA") {
		t.Fatalf("no compaction after the service came back: %s", shortText(got, 1500))
	}
}

// A conversation relayed from the host that does not fit the window (another agent's, never compacted) is folded
// before the first answer.
func TestE2ERelayLargerThanTheWindow(t *testing.T) {
	var rounds []*acphostv1.CanonicalRound
	for i := range 12 {
		rounds = append(rounds, &acphostv1.CanonicalRound{Items: []*acphostv1.CanonicalTurnItem{
			{Kind: "user", Text: fmt.Sprintf("EARLIER-QUESTION-%d-", i)}, {Kind: "assistant", Text: strings.Repeat("an earlier answer of many words ", 1100)}}})
	}
	rounds = FitRounds(rounds, 64000)
	if first := rounds[0].GetItems()[0].GetText(); !strings.Contains(first, "7 older rounds") || len(rounds) != 6 {
		t.Fatalf("%d rounds relayed, the first %q", len(rounds), first)
	}
	relay, err := EncodeRounds(rounds)
	if err != nil {
		t.Fatal(err)
	}
	e := startE2E(t, e2eConfig{relay: relay})
	task := &longTask{}
	e.llm.setRespond(func(req map[string]any) fakeReply {
		if requestTokens(req) > 64000 {
			return fakeReply{status: 400, failure: "This model's maximum context length is 64000 tokens. However, your messages resulted in 90000 tokens."}
		}
		return task.respond(req)
	})
	err = e.round("r1", "go on BETA")
	got := e.llm.last()
	t.Logf("%v; %d requests, the last %d tokens, %d summaries", err, e.llm.count(), requestTokens(got), task.summaries)
	if err != nil || requestTokens(got) > 64000 || !strings.Contains(requestText(got), "BETA") {
		t.Fatalf("the relayed conversation did not fit: %v", err)
	}
}

// Going on with a model whose window is smaller than the conversation: it is folded before the model has to read it.
func TestE2ESwitchToASmallerModel(t *testing.T) {
	windows := map[string]int{"fake-model": 64000, "large": 200000}
	e := startE2E(t, e2eConfig{extraModels: []map[string]any{{"id": "large", "contextWindow": windows["large"], "maxTokens": 4096, "input": []string{"text"}}},
		settings: map[string]any{"retry": map[string]any{"baseDelayMs": 10}}})
	task := &longTask{}
	e.llm.setRespond(func(req map[string]any) fakeReply {
		if model, _ := req["model"].(string); requestTokens(req) > windows[model] {
			return fakeReply{status: 400, failure: "This model's maximum context length is 64000 tokens."}
		}
		return task.respond(req)
	})
	use := func(model string) {
		t.Helper()
		if err := e.call(acp.MethodSessionSetConfig, acp.SessionSetConfigOptionParams{SessionID: e.session, ConfigID: "model", Value: model}, nil); err != nil {
			t.Fatal(err)
		}
	}
	use("large")
	task.steps = e.reads(14)
	e.mustRound("r1", "read every part ALPHA")
	before := requestTokens(e.llm.last())
	use("fake-model")
	e.mustRound("r2", "go on BETA")
	got := e.llm.last()
	t.Logf("%d tokens before, %d after on %v", before, requestTokens(got), got["model"])
	if got["model"] != "fake-model" || newestSummary(got) == 0 || !strings.Contains(requestText(got), "BETA") {
		t.Fatalf("after the switch: %s", shortText(requestText(got), 1500))
	}
}

func TestFitRoundsKeepsTheNewestAndTheSummary(t *testing.T) {
	round := func(text string, size int) *acphostv1.CanonicalRound {
		return &acphostv1.CanonicalRound{Items: []*acphostv1.CanonicalTurnItem{{Kind: "user", Text: text},
			{Kind: "assistant", Text: strings.Repeat("x", size)}, {Kind: "tool", OutputText: strings.Repeat("y", 1<<20)}}}
	}
	texts := func(rounds []*acphostv1.CanonicalRound) (out []string) {
		for _, r := range rounds {
			out = append(out, r.GetItems()[0].GetText()[:8])
		}
		return out
	}
	summary := round("<compacted_context_summary>…", 10)
	all := []*acphostv1.CanonicalRound{summary, round("question 1", 2000), round("question 2", 2000), round("question 3", 2000)}
	if got := FitRounds(all, 10_000); len(got) != 4 {
		t.Fatalf("what fits is left alone: %v", texts(got))
	}
	if got := texts(FitRounds(all, 3_000)); !slices.Equal(got, []string{"<compact", "<earlier", "question"}) {
		t.Fatalf("got %v", got)
	}
	if got := texts(FitRounds(all[1:], 1)); !slices.Equal(got, []string{"<earlier", "question"}) {
		t.Fatalf("the newest round always stays: %v", got)
	}
}
