package grok

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// exitOnClose is the agent's stdin for a stand-in that exits, as `grok agent
// stdio` does, when its stdin closes.
type exitOnClose struct {
	io.WriteCloser
	exit func()
}

func (w exitOnClose) Close() error {
	err := w.WriteCloser.Close()
	w.exit()
	return err
}

// Live builds are on: full is yolo inside the sandbox, a named exception.
func TestGrokServesLiveBuilds(t *testing.T) {
	if live, ok := adapter.Adapter(New()).(adapter.LiveCapable); !ok || !live.LiveSessions() {
		t.Fatal("grok does not serve live builds")
	}
}

// Live Grok runs on macOS only: elsewhere Rein cannot show the sandbox is on,
// so the build is refused before any process starts, with a line the person
// sees (a *adapter.Refusal).
func TestLiveStartRefusedOffMac(t *testing.T) {
	old := hostOS
	defer func() { hostOS = old }()
	for _, goos := range []string{"windows", "linux"} {
		hostOS = goos
		a := New()
		a.spawn = func(context.Context, adapter.RunSpec) (*process, error) {
			t.Fatal("a process started without a confirmed sandbox")
			return nil, nil
		}
		spec := baseSpec(adapter.PermissionFull)
		spec.Live = true
		_, err := a.Start(context.Background(), spec)
		var ref *adapter.Refusal
		if !errors.As(err, &ref) || !errors.Is(err, adapter.ErrNotSupported) {
			t.Fatalf("%s: Start = %v, want a Refusal wrapping ErrNotSupported", goos, err)
		}
		if !strings.Contains(ref.Line, "only on a Mac") {
			t.Errorf("%s: line %q does not say Mac only", goos, ref.Line)
		}
		for _, bad := range []string{"Rein", "OpenCode", "runtime"} {
			if strings.Contains(ref.Line, bad) {
				t.Errorf("line %q mentions %s", ref.Line, bad)
			}
		}
	}
}

// The live path, through the grok profile though the runner never takes it
// yet: a turn ends with a turn end, never the session, and the same process
// stays open until it is interrupted. No multi-turn recording of Grok
// exists, so this replays the one-turn pong.
func TestLiveSessionOutlivesItsTurn(t *testing.T) {
	// A replayed process stands in for the sandbox; other platforms refuse.
	old := hostOS
	defer func() { hostOS = old }()
	hostOS = "darwin"
	a, _ := replayAdapter(t, "pong.jsonl")
	inner := a.spawn
	a.spawn = func(ctx context.Context, spec adapter.RunSpec) (*process, error) {
		proc, err := inner(ctx, spec)
		if err == nil {
			proc.stdin = exitOnClose{proc.stdin, proc.kill}
		}
		return proc, err
	}
	spec := baseSpec(adapter.PermissionFull)
	spec.Live = true
	sess, err := a.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, ok := sess.(adapter.TurnStopper); !ok {
		t.Fatal("a live grok session cannot stop a turn")
	}

	var turn []adapter.Event
	timeout := time.After(10 * time.Second)
	for len(turn) == 0 || turn[len(turn)-1].Kind != adapter.EventTurnEnd {
		select {
		case ev := <-sess.Events():
			if ev.Kind.Terminal() {
				t.Fatalf("the session ended with its turn: %s %v", ev.Kind, ev.Err)
			}
			turn = append(turn, ev)
		case <-timeout:
			t.Fatalf("no turn end; got %v", kinds(turn))
		}
	}
	te := turn[len(turn)-1].TurnEnd
	if te == nil || te.Stopped || !strings.Contains(strings.ToLower(te.Text), "pong") {
		t.Errorf("turn end = %+v, want the agent's answer", te)
	}
	if countOfKind(turn, adapter.EventUsage) == 0 {
		t.Errorf("no usage in the turn: %v", kinds(turn))
	}

	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	rest := drain(t, sess)
	res, err := sess.Wait()
	if err != nil || len(rest) == 0 || rest[len(rest)-1].Kind != adapter.EventDone {
		t.Errorf("after the interrupt: %v, err %v; want a clean end", kinds(rest), err)
	}
	if res.Status != adapter.StatusInterrupted || res.SessionID != sess.ID() {
		t.Errorf("result = %+v, want interrupted on the session's id", res)
	}
	if res.Usage.InputTokens == 0 || res.Usage.Model == "" {
		t.Errorf("Result.Usage = %+v, want the turn's total on its model", res.Usage)
	}
}
