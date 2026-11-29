package collect

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/maxjacobson/seasoning-monitor/internal/pi"
)

func TestUpdatesReturnsLinesVerbatim(t *testing.T) {
	runner := pi.FakeRunner{Outputs: map[string]string{
		UpgradesCommand: "bash/stable 5.2.15-2+b4 arm64 [upgradable from: 5.2.15-2+b3]\n" +
			"\n" +
			"libssl3/stable 3.0.15-1~deb12u1 arm64 [upgradable from: 3.0.13-1~deb12u1]\n",
	}}
	lines, err := Collector{Runner: runner}.Updates(context.Background())
	if err != nil {
		t.Fatalf("Updates: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("blank lines should not count as upgrades, got %d: %q", len(lines), lines)
	}
	want := "bash/stable 5.2.15-2+b4 arm64 [upgradable from: 5.2.15-2+b3]"
	if lines[0] != want {
		t.Errorf("line 0 = %q, want the raw apt line %q", lines[0], want)
	}
}

func TestUpdatesEmpty(t *testing.T) {
	runner := pi.FakeRunner{Outputs: map[string]string{UpgradesCommand: ""}}
	lines, err := Collector{Runner: runner}.Updates(context.Background())
	if err != nil {
		t.Fatalf("Updates: %v", err)
	}
	if len(lines) != 0 {
		t.Errorf("expected no upgrades, got %q", lines)
	}
}

func TestUpdatesErrorIncludesOutput(t *testing.T) {
	runner := newScriptedRunner(func(string, int) (string, error) {
		return "some partial output", errors.New("command failed")
	})
	_, err := Collector{Runner: runner}.Updates(context.Background())
	if err == nil {
		t.Fatalf("expected an error")
	}
	if !strings.Contains(err.Error(), "some partial output") {
		t.Errorf("error should include the partial output, got: %v", err)
	}
}

func TestStreamUpgrade(t *testing.T) {
	runner := pi.FakeRunner{Streams: map[string]string{UpgradeCommand: "Reading package lists... Done\n"}}
	rc, err := Collector{Runner: runner}.StreamUpgrade(context.Background())
	if err != nil {
		t.Fatalf("StreamUpgrade: %v", err)
	}
	defer rc.Close()
	out, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if !strings.Contains(string(out), "Reading package lists") {
		t.Errorf("stream missing apt output:\n%s", out)
	}
}

func TestRefreshUpdatesRunsAptUpdateFirst(t *testing.T) {
	var order []string
	runner := newScriptedRunner(func(cmd string, _ int) (string, error) {
		order = append(order, cmd)
		switch cmd {
		case AptUpdateCommand:
			return "", nil
		case UpgradesCommand:
			return "bash/stable 1.2 arm64 [upgradable from: 1.1]\n", nil
		}
		return "", nil
	})
	lines, err := Collector{Runner: runner}.RefreshUpdates(context.Background())
	if err != nil {
		t.Fatalf("RefreshUpdates: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("expected the refreshed list, got %q", lines)
	}
	if len(order) != 2 || order[0] != AptUpdateCommand || order[1] != UpgradesCommand {
		t.Errorf("apt update must run before the listing, order: %q", order)
	}
}

func TestRefreshUpdatesReportsUpdateFailure(t *testing.T) {
	var listed bool
	runner := newScriptedRunner(func(cmd string, _ int) (string, error) {
		if cmd == UpgradesCommand {
			listed = true
		}
		return "", errors.New("ssh pi: exit status 100")
	})
	_, err := Collector{Runner: runner}.RefreshUpdates(context.Background())
	if err == nil {
		t.Fatalf("a failed apt update should fail the refresh")
	}
	if !strings.Contains(err.Error(), "refreshing package lists") {
		t.Errorf("error should say which step failed, got: %v", err)
	}
	if listed {
		t.Errorf("the listing must not run when apt update fails")
	}
}
