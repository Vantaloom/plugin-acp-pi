package bridge

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"vantaloom.dev/sdk/go/acp"
)

const summaryMark = "SUMMARY-MARK-"

// longTask answers like a model that reads one file after another; pi's own summary requests (they offer no tools) get
// numbered summaries.
type longTask struct {
	steps     []fakeReply
	summaries int
}

func (l *longTask) respond(req map[string]any) fakeReply {
	if len(requestTools(req)) == 0 {
		l.summaries++
		return fakeReply{text: fmt.Sprintf("%s%d: go on with the rest", summaryMark, l.summaries)}
	}
	if len(l.steps) == 0 {
		return fakeReply{text: "ok"}
	}
	next := l.steps[0]
	l.steps = l.steps[1:]
	return next
}

// reads writes n files of about 9k tokens and returns the steps that read them: a 64k window folds after a few.
func (e *e2e) reads(n int) []fakeReply {
	e.t.Helper()
	var steps []fakeReply
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("part-%02d.txt", i)
		var b strings.Builder
		for l := range 800 {
			fmt.Fprintf(&b, "file %d line %d lorem ipsum dolor sit amet\n", i, l)
		}
		if err := os.WriteFile(filepath.Join(e.workDir, name), []byte(b.String()), 0o600); err != nil {
			e.t.Fatal(err)
		}
		steps = append(steps, fakeReply{tools: []fakeToolCall{{"read", map[string]any{"path": name}}}})
	}
	return steps
}

func (e *e2e) round(id, text string) error {
	stop, err := e.prompt(text, map[string]any{"roundId": id})
	if err == nil && stop != "end_turn" {
		return fmt.Errorf("stopped as %q", stop)
	}
	return err
}

func (e *e2e) mustRound(id, text string) {
	e.t.Helper()
	if err := e.round(id, text); err != nil {
		e.t.Fatalf("round %s: %v\n%s", id, err, e.host.dump())
	}
}

func (e *e2e) rollback(id string, remaining int) bool {
	e.t.Helper()
	var res sessionRollbackResult
	if err := e.call(methodSessionRollback, sessionRollbackParams{SessionID: e.session, RoundID: id, Inclusive: true, RemainingRounds: remaining}, &res); err != nil {
		e.t.Fatalf("rollback %s: %v", id, err)
	}
	return res.Handled
}

func newestSummary(req map[string]any) int {
	text, n := requestText(req), 0
	for i := 1; i < 20; i++ {
		if strings.Contains(text, fmt.Sprintf("%s%d:", summaryMark, i)) {
			n = i
		}
	}
	return n
}

func sameContext(t *testing.T, what string, want, got map[string]any) {
	t.Helper()
	w, g := requestTokens(want), requestTokens(got)
	t.Logf("%s: %d tokens before, %d after", what, w, g)
	if newestSummary(want) != newestSummary(got) || g > w*102/100 || g < w*98/100 {
		t.Fatalf("%s: summary %d and %d tokens, want summary %d and %d", what, newestSummary(got), g, newestSummary(want), w)
	}
}

// A long task that pi compacts by itself several times: each compaction carries its summary, and a retry afterwards
// starts from exactly the context there was — also the retry of the long task itself.
func TestE2ELongTaskAndRollback(t *testing.T) {
	e := startE2E(t, e2eConfig{})
	task := &longTask{}
	e.llm.setRespond(task.respond)
	e.mustRound("r1", "first question ALPHA")
	task.steps = e.reads(14)
	e.mustRound("r2", "read every part BETA")
	e.mustRound("r3", "short question GAMMA")
	before := e.llm.last()
	done := e.host.all(func(u map[string]any) bool { return u["sessionUpdate"] == "context_compaction" && u["status"] == "completed" })
	if len(done) < 2 {
		t.Fatalf("pi compacted %d times", len(done))
	}
	for _, u := range done {
		s, _ := u["_meta"].(map[string]any)["summary"].(string)
		t.Logf("%q", s)
		if !strings.Contains(s, summaryMark) {
			t.Fatalf("no summary in %v", u)
		}
	}
	if !e.rollback("r3", 2) {
		t.Fatal("pi did not go back to before r3")
	}
	e.mustRound("r3b", "short question GAMMA")
	sameContext(t, "retry after the compactions", before, e.llm.last())
	if !e.rollback("r2", 1) {
		t.Fatal("pi did not go back to before r2")
	}
	e.mustRound("r2b", "short question DELTA")
	got := requestText(e.llm.last())
	if !strings.Contains(got, "ALPHA") || strings.Contains(got, "BETA") || strings.Contains(got, summaryMark) {
		t.Fatalf("going back to before the long task: %s", shortText(got, 2000))
	}
}

// A failed or stopped round can be taken back like any other, and what the user said into a running round belongs to it.
func TestE2EFailedRoundRollback(t *testing.T) {
	e := startE2E(t, e2eConfig{settings: map[string]any{"retry": map[string]any{"enabled": false}}})
	task := &longTask{}
	e.llm.setRespond(task.respond)
	e.mustRound("r1", "first question ALPHA")

	task.steps = append(e.reads(1), fakeReply{status: 400})
	if err := e.round("r2", "work BETA"); err == nil || !strings.Contains(err.Error(), "scripted failure") {
		t.Fatalf("the failure reads %v", err)
	}
	e.mustRound("r3", "go on GAMMA")
	if got := requestText(e.llm.last()); !strings.Contains(got, "BETA") || !strings.Contains(got, "file 1 line 5") {
		t.Fatal("going on after the failure lost what the failed round did")
	}
	if !e.rollback("r2", 1) {
		t.Fatal("no way back to before the failed round")
	}
	e.mustRound("r2b", "work again DELTA")
	if got := requestText(e.llm.last()); !strings.Contains(got, "ALPHA") || strings.Contains(got, "BETA") || strings.Contains(got, "GAMMA") {
		t.Fatal("the failed round is still there after going back")
	}

	// A round the user spoke into: the whole round goes, not only what came after the interjection.
	task.steps = e.reads(1)
	e.host.mu.Lock()
	e.host.inbox["step"] = []string{"INTERJECTION"}
	e.host.mu.Unlock()
	e.mustRound("r4", "long work EPSILON")
	hold := make(chan struct{})
	task.steps = []fakeReply{{hold: hold, text: "working on it"}}
	go func() {
		_ = e.call(acp.MethodSessionSteer, acp.SessionSteerParams{SessionID: e.session, Prompt: []acp.ContentBlock{acp.TextBlock("STEERED")}}, nil)
		close(hold)
	}()
	e.mustRound("r5", "more work ZETA")
	if !e.rollback("r5", 3) {
		t.Fatal("no way back to before r5")
	}
	e.mustRound("r5b", "last THETA")
	got := requestText(e.llm.last())
	if strings.Contains(got, "ZETA") || strings.Contains(got, "STEERED") || !strings.Contains(got, "EPSILON") {
		t.Fatalf("a round with a message sent into it did not go as a whole: %s", shortText(got, 3000))
	}
}

// pi dies (a crash, a kill): the next prompt starts it again on the same session.
func TestE2EGoesOnAfterPiDied(t *testing.T) {
	e := startE2E(t, e2eConfig{})
	task := &longTask{}
	e.llm.setRespond(task.respond)
	task.steps = e.reads(8)
	e.mustRound("r1", "read every part ALPHA")
	e.mustRound("r2", "question BETA")
	before := e.llm.last()
	s := e.bridge.lookup(e.session)
	_ = s.pi.mp.KillTree()
	<-s.pi.done
	e.mustRound("r3", "question GAMMA")
	got := e.llm.last()
	if !strings.Contains(requestText(got), "BETA") || newestSummary(got) != newestSummary(before) || requestTokens(got) > requestTokens(before)*11/10 {
		t.Fatalf("after the restart: %d tokens (was %d), summary %d (was %d)", requestTokens(got), requestTokens(before), newestSummary(got), newestSummary(before))
	}
	if !e.rollback("r2", 1) {
		t.Fatal("no way back after the restart")
	}
}
