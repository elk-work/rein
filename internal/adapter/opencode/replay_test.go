//go:build !windows

package opencode

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
)

// A stand-in `opencode acp` replaying a recording from testdata/ (made by
// testdata/record.mjs against OpenCode 2.4.5). Each agent frame waits for the
// client frame recorded before it, matched in order by method, so a turn's
// updates arrive only once the adapter has asked for it. The adapter's own
// session/set_config_option calls are answered at once and the recording's
// are dropped: the probe set modes the adapter does not.

// fakeKey replaces the recordings' blanked <KEY>.
const fakeKey = "sk-or-v1-FAKEKEYFORREINTESTS0123456789abcdef"

type op struct {
	await  string // a client method to wait for
	reply  string // or the id of an agent request to wait for the answer to
	recID  string // the recorded id of the awaited client request
	frame  map[string]json.RawMessage
	inResp string // for a frame answering a client request: its recorded id
}

// loadRecording splits a recording into one script per process.
func loadRecording(t *testing.T, name string, edit func(string) string) [][]op {
	t.Helper()
	f, err := os.Open("testdata/" + name + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var procs [][]op
	var cur []op
	dropped := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		line := strings.ReplaceAll(sc.Text(), "<KEY>", fakeKey)
		if edit != nil {
			line = edit(line)
		}
		var rec struct {
			Dir string                     `json:"dir"`
			Msg map[string]json.RawMessage `json:"msg"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatal(err)
		}
		var method string
		_ = json.Unmarshal(rec.Msg["method"], &method)
		id := string(rec.Msg["id"])
		switch rec.Dir {
		case "exit":
			procs, cur = append(procs, cur), nil
		case "client":
			switch {
			case method == methodSetConfig:
				dropped[id] = true
			case method != "":
				cur = append(cur, op{await: method, recID: id})
			default:
				cur = append(cur, op{reply: id})
			}
		case "agent":
			if method == "" && dropped[id] {
				continue
			}
			o := op{frame: rec.Msg}
			if method == "" {
				o.inResp = id
			}
			cur = append(cur, o)
		}
	}
	if len(cur) > 0 {
		procs = append(procs, cur)
	}
	return procs
}

type peer struct {
	t      *testing.T
	out    io.WriteCloser
	outMu  sync.Mutex
	msgs   chan acp.Message
	exited chan struct{}

	mu   sync.Mutex
	got  []acp.Message
	live map[string]json.RawMessage
}

// newPeer starts a stand-in process playing script.
func newPeer(t *testing.T, script []op) (*peer, *process) {
	toPeerR, toPeerW := io.Pipe()
	toClientR, toClientW := io.Pipe()
	p := &peer{t: t, out: toClientW, msgs: make(chan acp.Message, 64), exited: make(chan struct{}),
		live: map[string]json.RawMessage{}}
	go func() { // the client's frames
		defer close(p.msgs)
		dec := json.NewDecoder(toPeerR)
		for {
			var m acp.Message
			if dec.Decode(&m) != nil {
				return
			}
			p.mu.Lock()
			p.got = append(p.got, m)
			p.mu.Unlock()
			if m.Method == methodSetConfig {
				p.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{}})
				continue
			}
			p.msgs <- m
		}
	}()
	go p.play(script)
	var once sync.Once
	proc := &process{stdin: toPeerW, stdout: toClientR, stderr: &tail{n: 4},
		wait: func() error { <-p.exited; return nil },
		kill: func() { once.Do(func() { _ = toPeerR.Close() }) }}
	t.Cleanup(proc.kill)
	return p, proc
}

func (p *peer) play(script []op) {
	defer func() {
		for range p.msgs { // wait for the client to close stdin
		}
		_ = p.out.Close()
		close(p.exited)
	}()
	var stash []acp.Message
	next := func(match func(acp.Message) bool) (acp.Message, bool) {
		for i, m := range stash {
			if match(m) {
				stash = append(stash[:i], stash[i+1:]...)
				return m, true
			}
		}
		timeout := time.After(10 * time.Second)
		for {
			select {
			case m, ok := <-p.msgs:
				if !ok {
					return m, false
				}
				if match(m) {
					return m, true
				}
				stash = append(stash, m)
			case <-timeout:
				return acp.Message{}, false
			}
		}
	}
	for _, o := range script {
		switch {
		case o.await != "":
			m, ok := next(func(m acp.Message) bool { return m.Method == o.await })
			if !ok {
				return
			}
			p.mu.Lock()
			p.live[o.recID] = m.ID
			p.mu.Unlock()
		case o.reply != "":
			if _, ok := next(func(m acp.Message) bool { return m.Method == "" && string(m.ID) == o.reply }); !ok {
				return
			}
		default:
			frame := map[string]json.RawMessage{}
			for k, v := range o.frame {
				frame[k] = v
			}
			if o.inResp != "" {
				p.mu.Lock()
				frame["id"] = p.live[o.inResp]
				p.mu.Unlock()
			}
			p.write(frame)
		}
	}
}

func (p *peer) write(v any) {
	b, _ := json.Marshal(v)
	p.outMu.Lock()
	defer p.outMu.Unlock()
	_, _ = p.out.Write(append(b, '\n'))
}

// sent is every frame the client sent with method.
func (p *peer) sent(method string) []acp.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []acp.Message
	for _, m := range p.got {
		if m.Method == method {
			out = append(out, m)
		}
	}
	return out
}

// answers is every answer the client gave an agent request.
func (p *peer) answers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, m := range p.got {
		if m.Method == "" {
			out = append(out, string(m.Result))
		}
	}
	return out
}

// replayAdapter is an adapter whose next starts play the scripts, one each.
func replayAdapter(t *testing.T, scripts ...[]op) (*Adapter, *[]*peer) {
	peers := &[]*peer{}
	a := &Adapter{binary: Binary, Root: t.TempDir()}
	a.spawn = func(adapter.RunSpec, []string, func([]string) ([]string, map[string]string, error)) (*process, error) {
		p, proc := newPeer(t, scripts[len(*peers)])
		*peers = append(*peers, p)
		return proc, nil
	}
	return a, peers
}

// until reads events up to and including the first of kind, failing on a
// terminal event or a stall.
func until(t *testing.T, s adapter.Session, kind adapter.EventKind) []adapter.Event {
	t.Helper()
	var evs []adapter.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatalf("events closed before %s; got %v", kind, evs)
			}
			evs = append(evs, ev)
			if ev.Kind == kind {
				return evs
			}
			if ev.Kind.Terminal() {
				t.Fatalf("terminal %s before %s: %v", ev.Kind, kind, ev.Err)
			}
		case <-timeout:
			t.Fatalf("no %s within 10s; got %v", kind, evs)
		}
	}
}

func kinds(evs []adapter.Event) map[adapter.EventKind]int {
	out := map[adapter.EventKind]int{}
	for _, ev := range evs {
		out[ev.Kind]++
	}
	return out
}

// closeSession interrupts s and drains it to its end.
func closeSession(t *testing.T, s adapter.Session) adapter.Result {
	t.Helper()
	if err := s.Interrupt(t.Context()); err != nil {
		t.Fatal(err)
	}
	go func() {
		for range s.Events() {
		}
	}()
	done := make(chan adapter.Result, 1)
	go func() { r, _ := s.Wait(); done <- r }()
	select {
	case r := <-done:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("the session did not end after Interrupt")
		return adapter.Result{}
	}
}
