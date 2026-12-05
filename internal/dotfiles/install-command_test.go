package dotfiles

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type funcAction struct {
	name string
	fn   func() error
}

func (f funcAction) Run() error     { return f.fn() }
func (f funcAction) String() string { return f.name }

func TestRunActionsParallelBoundedAndOrderedErrors(t *testing.T) {
	const total = 20

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	actions := make([]Action, total)
	for i := range total {
		actions[i] = funcAction{
			name: fmt.Sprintf("[repo] go install cmd/p%02d", i),
			fn: func() error {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				// Make earlier failing actions finish slower than later ones
				// to verify error order follows action order, not completion order.
				if i == 2 {
					time.Sleep(30 * time.Millisecond)
					inFlight.Add(-1)
					return errors.New("fail-2")
				}
				if i == 15 {
					time.Sleep(5 * time.Millisecond)
					inFlight.Add(-1)
					return errors.New("fail-15")
				}
				time.Sleep(10 * time.Millisecond)
				inFlight.Add(-1)
				return nil
			},
		}
	}

	var stdout, stderr bytes.Buffer
	d := &Dotfiles{
		Stdout:  &stdout,
		Stderr:  &stderr,
		Verbose: true,
	}

	d.runActionsParallel(actions, maxGoInstallWorkers)

	limit := min(maxGoInstallWorkers, max(1, runtime.GOMAXPROCS(0)))
	if got := int(maxInFlight.Load()); got > limit {
		t.Errorf("max concurrent workers = %d, want <= %d", got, limit)
	}
	if limit > 1 && maxInFlight.Load() < 2 {
		t.Errorf("expected concurrent execution, got max in-flight = %d", maxInFlight.Load())
	}

	if len(d.runErrors) != 2 {
		t.Fatalf("got %d errors (%v), want 2", len(d.runErrors), d.runErrors)
	}
	if !strings.Contains(d.runErrors[0].Error(), "cmd/p02") || !strings.Contains(d.runErrors[0].Error(), "fail-2") {
		t.Errorf("first error = %v, want cmd/p02 fail-2", d.runErrors[0])
	}
	if !strings.Contains(d.runErrors[1].Error(), "cmd/p15") || !strings.Contains(d.runErrors[1].Error(), "fail-15") {
		t.Errorf("second error = %v, want cmd/p15 fail-15", d.runErrors[1])
	}

	gotStderr := stderr.String()
	for _, want := range []string{
		"error: [repo] go install cmd/p02: fail-2\n",
		"error: [repo] go install cmd/p15: fail-15\n",
	} {
		if !strings.Contains(gotStderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", gotStderr, want)
		}
	}
}
