package collect

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// UpgradesCommand lists packages with available upgrades. It is read-only: it
// only reads the apt package lists, so it needs no sudo. stderr is discarded
// because apt prints its "Listing..." notice there; stdout then carries
// nothing but upgrade lines.
const UpgradesCommand = `apt list --upgradable 2>/dev/null`

// UpgradeCommand updates the Rust toolchains and then applies all available
// package upgrades. Like DeployCommand and RebootCommand it mutates the host,
// so callers must confirm before running it. -y answers apt's prompt, since
// the ssh session is non-interactive and cannot. rustup runs first so that a
// toolchain failure is loud before apt touches any packages.
const UpgradeCommand = `rustup update && sudo apt full-upgrade -y`

// AptUpdateCommand refreshes the apt package lists from the network. It
// needs sudo but changes no installed packages; -qq keeps it quiet, since
// only its exit status and errors matter.
const AptUpdateCommand = `sudo apt update -qq`

// Updates returns the raw `apt list --upgradable` output, one line per
// upgradable package, treated as unstructured text: the monitor only counts
// and displays the lines rather than parsing package names and versions.
func (c Collector) Updates(ctx context.Context) ([]string, error) {
	out, err := c.Runner.Run(ctx, UpgradesCommand)
	if err != nil {
		if trimmed := strings.TrimSpace(out); trimmed != "" {
			return nil, fmt.Errorf("%w: %s", err, trimmed)
		}
		return nil, err
	}
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

// StreamUpgrade runs the full upgrade and returns a reader over apt's output
// as it is produced. Closing the reader stops the upgrade.
func (c Collector) StreamUpgrade(ctx context.Context) (io.ReadCloser, error) {
	return c.Runner.Stream(ctx, UpgradeCommand)
}

// RefreshUpdates refreshes the package lists with apt update and then lists
// the upgradable packages, so the count reflects what the network currently
// offers rather than whatever the host cached.
func (c Collector) RefreshUpdates(ctx context.Context) ([]string, error) {
	if _, err := c.Runner.Run(ctx, AptUpdateCommand); err != nil {
		return nil, fmt.Errorf("refreshing package lists: %w", err)
	}
	return c.Updates(ctx)
}
