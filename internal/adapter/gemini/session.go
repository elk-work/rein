package gemini

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
	"github.com/elk-work/rein/internal/secretenv"
)

// session is one `gemini --experimental-acp` process: an [acp.Session] on
// Gemini's Profile, its events passed on with a stored key redacted, and a
// Google sign-in nobody can finish turned into "set up Gemini CLI first".
type session struct {
	*acp.Session
	red    *secretenv.Redactor
	signIn atomic.Bool
	events chan adapter.Event
	model  string // the queue's model, until Gemini names one (usage.go)
	stderr *stderrWatch
	home   string // the private home, where 0.30.0 records its usage

	usageMu    sync.Mutex
	counted    map[string]bool // model calls in the record already counted
	fromResult bool            // usage comes on the prompt result
}

// signInMarkers are Gemini CLI's words when it is not signed in and starts a
// Google sign-in. Headless, nobody is there to finish it, so seeing one stops
// the session at once and the run fails as "set up Gemini CLI first".
var signInMarkers = []string{"Opening authentication page", "Waiting for auth", "Code Assist login required",
	"Please visit the following URL to authorize"}

// noKeyMarkers are Gemini CLI's words when it has no key: the stream-json
// path's, and over ACP session/new's (0.30.0 and 0.73.0, probed).
var noKeyMarkers = []string{"must specify the GEMINI_API_KEY", "Gemini API key is missing"}

// heartbeat is how often a long stream of text reaches the run as progress.
const heartbeat = 5 * time.Second

// startACP starts Gemini CLI over ACP. Gemini speaks plain ACP, so its Profile
// is only its spawn (docs/adapter-gemini.md, "ACP").
func (a *Adapter) startACP(ctx context.Context, spec adapter.RunSpec, bin string, args []string, h *home, key string) (adapter.Session, error) {
	s := &session{red: secretenv.NewRedactor(keyValues(key)), events: make(chan adapter.Event), model: spec.Model,
		home: h.dir, counted: map[string]bool{}}
	stderr := &stderrWatch{limit: 64 << 10, markers: signInMarkers, fold: true}
	s.stderr = stderr
	var waitProc func() error
	// Plan mode is Gemini's own policy, with no sandbox behind it: a
	// one-turn read_only run answers its asks "no".
	p := acp.Profile{Kind: Kind, Heartbeat: heartbeat, DenyReadOnlyAsks: true,
		OnPromptResult: s.onPromptResult, OnFinish: s.onFinish,
		Start: func(context.Context, adapter.RunSpec) (*acp.Process, error) {
			cmd := exec.Command(bin, args...)
			cmd.Dir = spec.WorktreeDir
			cmd.Env = h.childEnv(spec.InheritedEnv(), spec.Env, key)
			setProcAttr(cmd)
			// A Google sign-in nobody is there to finish stops the session at once.
			exited := make(chan struct{})
			stderr.onSignIn = func() { s.signIn.Store(true); kill(cmd, exited) }
			cmd.Stderr = stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				return nil, fmt.Errorf("gemini: stdin pipe: %w", err)
			}
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				return nil, fmt.Errorf("gemini: stdout pipe: %w", err)
			}
			if err := cmd.Start(); err != nil {
				return nil, fmt.Errorf("gemini: starting %s: %w", bin, err)
			}
			var once sync.Once
			var waitErr error
			waitProc = func() error { once.Do(func() { waitErr = cmd.Wait(); close(exited) }); return waitErr }
			return &acp.Process{Stdin: stdin, Stdout: stdout,
				Stderr:   func() string { return lastLines(s.red.String(stderr.String()), 20) },
				Wait:     waitProc,
				Kill:     func() { kill(cmd, exited) },
				ExitCode: func() int { return exitCode(cmd) },
				Cleanup:  h.remove}, nil
		}}
	// The private home's settings carry the run's MCP servers (home.go); sent
	// in session/new as well, each would be offered twice.
	acpSpec := spec
	acpSpec.MCPServers = nil
	as, err := acp.NewSession(ctx, p, acpSpec)
	if err != nil {
		if waitProc != nil {
			// The session has killed it; once it is gone its stderr is all
			// read, and says whether it wanted a key or a sign-in.
			_ = waitProc()
		}
		return nil, s.mapErr(err)
	}
	s.Session = as
	// The relay first: the session's events are already flowing, and an Emit
	// waits on them.
	go s.relay()
	if spec.Effort != "" {
		as.Emit(adapter.Event{Kind: adapter.EventProgress,
			Text: fmt.Sprintf("effort %s was not applied: Gemini CLI has no effort setting", spec.Effort)})
	}
	return s, nil
}

// kill ends the process group, twice: a child forked at the instant of the
// first SIGKILL can miss it and keep stdout open. Not the second time once
// the process has been waited for: its group id may be another's by then.
func kill(cmd *exec.Cmd, exited <-chan struct{}) {
	_ = killProcess(cmd)
	time.AfterFunc(killRepeat, func() {
		select {
		case <-exited:
		default:
			_ = killProcess(cmd)
		}
	})
}

const killRepeat = 250 * time.Millisecond

func exitCode(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	return cmd.ProcessState.ExitCode()
}

// mapErr is how an error reaches the run: a sign-in or a missing key as "set
// up Gemini CLI first", anything else with a stored key redacted.
func (s *session) mapErr(err error) error {
	if err == nil {
		return nil
	}
	if s.signIn.Load() {
		return notSetUp("Gemini CLI started a Google sign-in, which a run never uses")
	}
	text := s.red.String(err.Error())
	said := strings.ToLower(text + s.stderr.String())
	for _, m := range noKeyMarkers {
		if strings.Contains(said, strings.ToLower(m)) {
			return notSetUp("Gemini CLI found no Gemini API key on this computer")
		}
	}
	if text != err.Error() {
		return &redacted{text: text, err: err}
	}
	return err
}

// redacted is an error with a stored key taken out of its words, and its
// chain kept, so the run loop still routes it.
type redacted struct {
	text string
	err  error
}

func (e *redacted) Error() string { return e.text }
func (e *redacted) Unwrap() error { return e.err }

// relay passes the session's events on with a stored key redacted from every
// field that carries the agent's words.
func (s *session) relay() {
	defer close(s.events)
	for ev := range s.Session.Events() {
		ev.Text = s.red.String(ev.Text)
		ev.Raw = s.red.Bytes(ev.Raw)
		ev.Err = s.mapErr(ev.Err)
		if ev.Err != nil {
			ev.Text = ev.Err.Error()
		}
		if t := ev.Tool; t != nil {
			c := *t
			c.Input = s.red.Bytes(c.Input)
			ev.Tool = &c
		}
		if p := ev.Permission; p != nil {
			c := *p
			c.Summary, c.Tool, c.Input = s.red.String(c.Summary), s.red.String(c.Tool), s.red.Bytes(c.Input)
			ev.Permission = &c
		}
		if te := ev.TurnEnd; te != nil {
			c := *te
			c.Text = s.red.String(c.Text)
			ev.TurnEnd = &c
		}
		if r := ev.Result; r != nil {
			c := *r
			c.Summary = s.red.String(c.Summary)
			ev.Result = &c
		}
		s.events <- ev
	}
}

// Events implements [adapter.Session].
func (s *session) Events() <-chan adapter.Event { return s.events }

// Wait implements [adapter.Session].
func (s *session) Wait() (adapter.Result, error) {
	res, err := s.Session.Wait()
	res.Summary = s.red.String(res.Summary)
	return res, s.mapErr(err)
}

// Telemetry implements [adapter.Telemeter]: the model Gemini named, if any.
func (s *session) Telemetry() adapter.SessionTelemetry {
	if m := s.Model(); m != "" {
		return adapter.SessionTelemetry{Model: m}
	}
	return adapter.SessionTelemetry{Model: s.model}
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// stderrWatch keeps the last limit bytes of stderr and calls onSignIn once if
// the program says it is starting a Google sign-in.
type stderrWatch struct {
	mu       sync.Mutex
	limit    int
	markers  []string
	fold     bool
	buf      []byte
	fired    bool
	onSignIn func()
}

func (w *stderrWatch) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	if over := len(w.buf) - w.limit; over > 0 {
		w.buf = w.buf[over:]
	}
	fire := false
	if !w.fired {
		text := string(w.buf)
		if w.fold {
			text = strings.ToLower(text)
		}
		for _, m := range w.markers {
			if w.fold {
				m = strings.ToLower(m)
			}
			if strings.Contains(text, m) {
				w.fired, fire = true, true
				break
			}
		}
	}
	w.mu.Unlock()
	if fire && w.onSignIn != nil {
		w.onSignIn()
	}
	return len(p), nil
}

func (w *stderrWatch) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}

// keyValues is what a session's redactor hides: a stored key, when there is
// one.
func keyValues(key string) map[string]string {
	if key == "" {
		return nil
	}
	return map[string]string{KeyName: key}
}
