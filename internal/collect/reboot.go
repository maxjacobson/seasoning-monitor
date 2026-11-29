package collect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// RebootCommand reboots the host. Like DeployCommand it mutates the host, so
// callers must confirm before running it. `sudo -n` refuses to prompt for a
// password, so the command fails fast instead of hanging when the ssh user
// cannot run shutdown non-interactively; that needs a sudoers rule on the Pi.
const RebootCommand = `sudo -n shutdown -r now`

// bootIDCommand reads the kernel's random boot id, which changes on every
// reboot. It is how the monitor tells "ssh is back on a fresh boot" from "ssh
// never went down".
const bootIDCommand = `cat /proc/sys/kernel/random/boot_id`

// appActiveCommand reports the Rails unit's current state. `systemctl
// is-active` prints the state and exits nonzero for anything but active, so
// callers must look at the output, not just the error.
var appActiveCommand = fmt.Sprintf("systemctl is-active %s", appUnit)

const (
	// rebootPoll is how often the host is probed while waiting for it to come
	// back.
	rebootPoll = 5 * time.Second
	// rebootStartGrace is how long the old boot id may keep answering after
	// the reboot is requested before the monitor concludes the reboot never
	// started (e.g. sudo was denied but printed nothing recognizable).
	rebootStartGrace = 20 * time.Second
	// rebootTimeout bounds the whole wait, from dispatch to the app being up.
	rebootTimeout = 5 * time.Minute
)

// StreamReboot reboots the host and returns a reader over its progress: one
// line per phase (requesting, host going down, host back, app running) plus
// the total time to come back up. Closing the reader stops waiting, but the
// reboot itself has already been dispatched and cannot be cancelled. Close
// reports an error if the host never came back or the app never started.
func (c Collector) StreamReboot(ctx context.Context) (io.ReadCloser, error) {
	return c.streamReboot(ctx, rebootPoll, rebootStartGrace, rebootTimeout)
}

func (c Collector) streamReboot(ctx context.Context, poll, grace, timeout time.Duration) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer pw.Close()
		done <- c.reboot(ctx, pw, poll, grace, timeout)
	}()
	return &rebootReader{pipe: pr, done: done}, nil
}

// rebootReader adapts the reboot orchestration to the stream machinery: Read
// yields progress lines, and Close waits for the orchestration to finish and
// reports whether the host came back.
type rebootReader struct {
	pipe *io.PipeReader
	done chan error
	once sync.Once
	err  error
}

func (r *rebootReader) Read(p []byte) (int, error) { return r.pipe.Read(p) }

func (r *rebootReader) Close() error {
	r.once.Do(func() {
		_ = r.pipe.Close()
		r.err = <-r.done
	})
	return r.err
}

// reboot dispatches the reboot command and then waits, writing progress lines
// to w, until the host is back up and the Rails app is running. It returns nil
// once the app is up, or an error explaining which phase gave up.
func (c Collector) reboot(ctx context.Context, w io.Writer, poll, grace, timeout time.Duration) error {
	start := time.Now()

	before, err := c.poll(ctx, bootIDCommand)
	if err != nil {
		return fmt.Errorf("reading boot id before reboot: %w", err)
	}
	before = strings.TrimSpace(before)

	say := func(format string, args ...any) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err := fmt.Fprintf(w, format+"\n", args...)
		return err
	}

	if err := say("requesting reboot: %s", RebootCommand); err != nil {
		return err
	}
	out, err := c.dispatch(ctx, RebootCommand)
	if trimmed := strings.TrimSpace(out); trimmed != "" {
		if err := say("%s", trimmed); err != nil {
			return err
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.Contains(out, "sudo") {
			return fmt.Errorf("reboot command failed: %s", strings.TrimSpace(out))
		}
		// The ssh connection usually dies as the host goes down, which is not
		// a failure. If the reboot truly failed, the boot id never changes.
		if err := say("ssh connection closed; the host is going down"); err != nil {
			return err
		}
	}

	deadline := time.Now().Add(timeout)
	heartbeat := 3 * poll
	var lastBeat time.Time
	waiting := func(what string) error {
		if !lastBeat.IsZero() && time.Since(lastBeat) < heartbeat {
			return nil
		}
		lastBeat = time.Now()
		return say("waiting for %s... (%s)", what, shortDuration(time.Since(start)))
	}

	var backAt time.Time
	for backAt.IsZero() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("host did not come back within %s", shortDuration(timeout))
		}
		id, err := c.poll(ctx, bootIDCommand)
		switch id := strings.TrimSpace(id); {
		case err == nil && id != "" && id != before:
			backAt = time.Now()
		case err == nil && time.Since(start) > grace:
			return errors.New("host is still up; the reboot never started")
		default:
			// Host is down or unreachable, or still shutting down. Keep waiting.
			if err := waiting("the host to come back"); err != nil {
				return err
			}
		}
		if backAt.IsZero() {
			if err := sleepCtx(ctx, poll); err != nil {
				return err
			}
		}
	}
	if err := say("host is back after %s; waiting for %s to start", shortDuration(backAt.Sub(start)), appUnit); err != nil {
		return err
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		state, _ := c.poll(ctx, appActiveCommand)
		switch state := strings.TrimSpace(state); state {
		case "active", "activating":
			return say("%s is %s; back up in %s", appUnit, state, shortDuration(time.Since(start)))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not start within %s", appUnit, shortDuration(timeout))
		}
		if err := waiting(appUnit); err != nil {
			return err
		}
		if err := sleepCtx(ctx, poll); err != nil {
			return err
		}
	}
}

// dispatch runs the reboot command with its own timeout, since the ssh
// connection may die partway through and must not hang the caller.
func (c Collector) dispatch(ctx context.Context, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return c.Runner.Run(ctx, command)
}

// poll runs a short command with a per-call timeout, so an unreachable host
// costs a few seconds rather than a hung wait.
func (c Collector) poll(ctx context.Context, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Runner.Run(ctx, command)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
