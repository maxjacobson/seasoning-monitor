package collect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// scriptedRunner answers Run calls by delegating to fn, which receives the
// command and a per-command call count, so a fake host can change state over
// time (down, then back up).
type scriptedRunner struct {
	calls map[string]int
	fn    func(cmd string, n int) (string, error)
}

func newScriptedRunner(fn func(cmd string, n int) (string, error)) *scriptedRunner {
	return &scriptedRunner{calls: map[string]int{}, fn: fn}
}

func (r *scriptedRunner) Run(_ context.Context, cmd string) (string, error) {
	r.calls[cmd]++
	return r.fn(cmd, r.calls[cmd])
}

func (r *scriptedRunner) Stream(_ context.Context, _ string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func readReboot(t *testing.T, c Collector, poll, grace, timeout time.Duration) (string, error) {
	t.Helper()
	rc, err := c.streamReboot(context.Background(), poll, grace, timeout)
	if err != nil {
		t.Fatalf("streamReboot: %v", err)
	}
	out, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("reading progress: %v", err)
	}
	return string(out), rc.Close()
}

func TestStreamRebootHappyPath(t *testing.T) {
	const oldID, newID = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	rebooted := false
	runner := newScriptedRunner(func(cmd string, n int) (string, error) {
		switch cmd {
		case RebootCommand:
			rebooted = true
			return "", nil
		case bootIDCommand:
			if !rebooted || n <= 1 {
				return oldID + "\n", nil
			}
			return newID + "\n", nil
		case appActiveCommand:
			return "active\n", nil
		}
		return "", fmt.Errorf("unexpected command: %s", cmd)
	})

	out, err := readReboot(t, Collector{Runner: runner}, time.Millisecond, 10*time.Millisecond, time.Second)
	if err != nil {
		t.Fatalf("reboot should succeed, got: %v", err)
	}
	for _, want := range []string{
		"requesting reboot",
		RebootCommand,
		"host is back",
		"seasoning.service to start",
		"seasoning.service is active",
		"back up in",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("progress missing %q:\n%s", want, out)
		}
	}
}

func TestStreamRebootWaitsForActivatingApp(t *testing.T) {
	const oldID, newID = "old", "new"
	runner := newScriptedRunner(func(cmd string, n int) (string, error) {
		switch cmd {
		case RebootCommand:
			return "", nil
		case bootIDCommand:
			if n <= 1 {
				return oldID + "\n", nil
			}
			return newID + "\n", nil
		case appActiveCommand:
			if n < 3 {
				// systemctl is-active exits nonzero for non-active states.
				return "inactive\n", errors.New("exit status 3")
			}
			return "activating\n", nil
		}
		return "", fmt.Errorf("unexpected command: %s", cmd)
	})

	out, err := readReboot(t, Collector{Runner: runner}, time.Millisecond, 10*time.Millisecond, time.Second)
	if err != nil {
		t.Fatalf("reboot should succeed, got: %v", err)
	}
	if !strings.Contains(out, "seasoning.service is activating") {
		t.Errorf("progress should report the activating state:\n%s", out)
	}
}

func TestStreamRebootSudoDenied(t *testing.T) {
	runner := newScriptedRunner(func(cmd string, n int) (string, error) {
		switch cmd {
		case RebootCommand:
			return "sudo: a password is required\n", errors.New("ssh pi: exit status 1")
		case bootIDCommand:
			return "same-boot-id\n", nil
		}
		return "", fmt.Errorf("unexpected command: %s", cmd)
	})

	out, err := readReboot(t, Collector{Runner: runner}, time.Millisecond, time.Second, time.Second)
	if err == nil {
		t.Fatalf("a denied sudo should fail the reboot")
	}
	if !strings.Contains(err.Error(), "password") {
		t.Errorf("error should explain the sudo failure, got: %v", err)
	}
	if !strings.Contains(out, "sudo: a password is required") {
		t.Errorf("the remote output should be shown to the user:\n%s", out)
	}
}

func TestStreamRebootHostNeverComesBack(t *testing.T) {
	runner := newScriptedRunner(func(cmd string, n int) (string, error) {
		switch cmd {
		case RebootCommand:
			return "", nil
		case bootIDCommand:
			if n <= 1 {
				return "old\n", nil
			}
			return "", errors.New("connection refused")
		}
		return "", fmt.Errorf("unexpected command: %s", cmd)
	})

	_, err := readReboot(t, Collector{Runner: runner}, time.Millisecond, time.Second, 50*time.Millisecond)
	if err == nil {
		t.Fatalf("a host that never returns should time out")
	}
	if !strings.Contains(err.Error(), "did not come back") {
		t.Errorf("error should mention the timeout, got: %v", err)
	}
}

func TestStreamRebootNeverStarted(t *testing.T) {
	// The reboot command succeeds but the host stays up (say, a shutdown that
	// was cancelled server-side). The unchanged boot id gives it away.
	runner := newScriptedRunner(func(cmd string, n int) (string, error) {
		switch cmd {
		case RebootCommand:
			return "", nil
		case bootIDCommand:
			return "same-boot-id\n", nil
		}
		return "", fmt.Errorf("unexpected command: %s", cmd)
	})

	_, err := readReboot(t, Collector{Runner: runner}, time.Millisecond, 10*time.Millisecond, time.Second)
	if err == nil {
		t.Fatalf("a reboot that never starts should fail")
	}
	if !strings.Contains(err.Error(), "never started") {
		t.Errorf("error should say the reboot never started, got: %v", err)
	}
}

func TestStreamRebootAppNeverStarts(t *testing.T) {
	runner := newScriptedRunner(func(cmd string, n int) (string, error) {
		switch cmd {
		case RebootCommand:
			return "", nil
		case bootIDCommand:
			if n <= 1 {
				return "old\n", nil
			}
			return "new\n", nil
		case appActiveCommand:
			return "failed\n", errors.New("exit status 3")
		}
		return "", fmt.Errorf("unexpected command: %s", cmd)
	})

	_, err := readReboot(t, Collector{Runner: runner}, time.Millisecond, 10*time.Millisecond, 50*time.Millisecond)
	if err == nil {
		t.Fatalf("an app that never starts should time out")
	}
	if !strings.Contains(err.Error(), "did not start") {
		t.Errorf("error should mention the app timeout, got: %v", err)
	}
}
