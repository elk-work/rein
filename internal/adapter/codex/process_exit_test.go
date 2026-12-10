package codex

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/elk-work/rein/internal/adapter"
)

// Keep stdout open after process exit, as an inherited pipe can be. Only the
// process watcher, not EOF or an idle timeout, can end this silent session.
func TestProcessExitEndsSilentSessionWithinAMinute(t *testing.T) {
	for _, waitErr := range []error{nil, errors.New("exit status 1")} {
		name := "clean_exit"
		if waitErr != nil {
			name = "failed_exit"
		}
		t.Run(name, func(t *testing.T) {
			stdout, writer := io.Pipe()
			defer stdout.Close()
			defer writer.Close()
			stdin, input := io.Pipe()
			defer stdin.Close()
			defer input.Close()
			exited := make(chan struct{})
			proc := &process{
				stdin: input, stdout: stdout, stderrTail: newTail(4),
				wait: func() error { <-exited; return waitErr },
				kill: func() {}, exitCode: func() int { return 0 },
			}
			s := newSession(New(), adapter.RunSpec{}, proc, sandboxReadOnly, approvalNever)
			s.run()
			close(exited)
			select {
			case ev := <-s.Events():
				if ev.Kind != adapter.EventError || ev.Err == nil || !strings.Contains(ev.Err.Error(), "exited") {
					t.Fatalf("exit event = %+v", ev)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("process exit was not reported promptly (well within one minute)")
			}
			if _, ok := <-s.Events(); ok {
				t.Fatal("event stream remained open")
			}
			result, err := s.Wait()
			if err == nil || result.Status != adapter.StatusFailed {
				t.Fatalf("Wait = %+v, %v", result, err)
			}
		})
	}
}
