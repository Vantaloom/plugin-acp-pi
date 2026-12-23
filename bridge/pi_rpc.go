package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vantaloom.dev/sdk/go/proc"
)

// piProc is one `pi --mode rpc` child: JSONL commands on its stdin, JSONL responses / session events / extension UI
// requests on its stdout (split on LF only — pi's strings may carry U+2028), diagnostics on stderr.
type piProc struct {
	mp      *proc.ManagedProcess
	stdin   *io.PipeWriter
	writeMu sync.Mutex
	seq     atomic.Uint64
	stderr  *tailBuffer

	mu      sync.Mutex
	pending map[string]chan piResponse
	exited  bool
	exitErr error
	done    chan struct{}

	// onEvent gets every session event in pi's order, on the reader goroutine (it must not block for long).
	onEvent func(typ string, raw json.RawMessage)
	// onUIRequest gets every extension UI request; dialogs must be answered with respondUI / cancelUI.
	onUIRequest func(req uiRequest)
}

type piResponse struct {
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type uiRequest struct {
	ID          string   `json:"id"`
	Method      string   `json:"method"`
	Title       string   `json:"title"`
	Message     string   `json:"message"`
	Placeholder string   `json:"placeholder"`
	Options     []string `json:"options"`
	NotifyType  string   `json:"notifyType"`
}

type piSpec struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

// errPiExited is what a call waiting on pi gets when the process is gone.
var errPiExited = errors.New("pi exited")

func startPi(ctx context.Context, spec piSpec, onEvent func(string, json.RawMessage), onUI func(uiRequest)) (*piProc, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &piProc{
		stdin:       inW,
		stderr:      newTailBuffer(16 << 10),
		pending:     map[string]chan piResponse{},
		done:        make(chan struct{}),
		onEvent:     onEvent,
		onUIRequest: onUI,
	}
	mp, err := proc.Start(ctx, proc.Spec{
		Path:   spec.Path,
		Args:   spec.Args,
		Dir:    spec.Dir,
		Env:    spec.Env,
		Stdin:  inR,
		Stdout: outW,
		Stderr: p.stderr,
	})
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("start pi: %w", err)
	}
	p.mp = mp
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		p.readLoop(outR)
	}()
	go func() {
		werr := mp.Wait()
		_ = outW.Close()
		_ = inR.Close()
		<-readDone
		p.markExited(werr)
	}()
	return p, nil
}

func (p *piProc) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			p.handleLine(bytes.TrimRight(line, "\r\n"))
		}
		if err != nil {
			_, _ = io.Copy(io.Discard, br)
			return
		}
	}
}

func (p *piProc) handleLine(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var head struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		p.stderr.note("pi wrote a line that is not JSON: " + shortText(string(line), 200))
		return
	}
	switch head.Type {
	case "response":
		var res piResponse
		_ = json.Unmarshal(line, &res)
		p.mu.Lock()
		ch := p.pending[head.ID]
		delete(p.pending, head.ID)
		p.mu.Unlock()
		if ch != nil {
			ch <- res
		}
	case "extension_ui_request":
		var req uiRequest
		if json.Unmarshal(line, &req) == nil && p.onUIRequest != nil {
			p.onUIRequest(req)
		}
	default:
		if p.onEvent != nil {
			p.onEvent(head.Type, json.RawMessage(bytes.Clone(line)))
		}
	}
}

func (p *piProc) markExited(err error) {
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return
	}
	p.exited = true
	p.exitErr = err
	pending := p.pending
	p.pending = map[string]chan piResponse{}
	p.mu.Unlock()
	for _, ch := range pending {
		close(ch)
	}
	close(p.done)
}

func (p *piProc) hasExited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

// exitReason says why pi is gone: its exit status and the end of what it wrote to stderr.
func (p *piProc) exitReason() string {
	p.mu.Lock()
	err := p.exitErr
	p.mu.Unlock()
	msg := "pi exited"
	if err != nil {
		msg += " (" + err.Error() + ")"
	}
	if tail := strings.TrimSpace(p.stderr.String()); tail != "" {
		msg += ": " + shortText(tail, 2000)
	}
	return msg
}

func (p *piProc) write(record any) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := p.stdin.Write(raw); err != nil {
		return fmt.Errorf("%w: %s", errPiExited, p.exitReason())
	}
	return nil
}

// call sends one command and waits for its response. A response with success=false is an error carrying pi's text.
func (p *piProc) call(ctx context.Context, cmd map[string]any) (json.RawMessage, error) {
	id := fmt.Sprintf("vtl-%d", p.seq.Add(1))
	cmd["id"] = id
	ch := make(chan piResponse, 1)
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", errPiExited, p.exitReason())
	}
	p.pending[id] = ch
	p.mu.Unlock()
	if err := p.write(cmd); err != nil {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, err
	}
	select {
	case res, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("%w: %s", errPiExited, p.exitReason())
		}
		if !res.Success {
			typ, _ := cmd["type"].(string)
			return nil, fmt.Errorf("pi %s: %s", typ, firstNonEmpty(res.Error, "failed"))
		}
		return res.Data, nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (p *piProc) respondUI(id, value string) error {
	return p.write(map[string]any{"type": "extension_ui_response", "id": id, "value": value})
}

func (p *piProc) cancelUI(id string) error {
	return p.write(map[string]any{"type": "extension_ui_response", "id": id, "cancelled": true})
}

// stop closes pi's stdin (its orderly shutdown) and kills the tree if it has not exited within the grace period.
func (p *piProc) stop(grace time.Duration) {
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(grace):
		_ = p.mp.KillTree()
		<-p.done
	}
}

// tailBuffer keeps the last bytes written to it (pi's stderr), for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer { return &tailBuffer{max: max} }

func (t *tailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	t.mu.Unlock()
	return len(b), nil
}

func (t *tailBuffer) note(s string) { _, _ = t.Write([]byte(s + "\n")) }

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func shortText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
