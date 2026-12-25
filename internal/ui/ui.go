// Package ui renders the seasoning-monitor terminal interface.
package ui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/maxjacobson/seasoning-monitor/internal/collect"
)

type mode int

const (
	modeSummary mode = iota
	modeLogs
	modeConfirm
	modeUpdates
)

const (
	scrollStep   = 8
	logBacklog   = 300
	maxLogLines  = 5000
	channelDepth = 256

	// defaultRefresh is how often the summary reloads itself.
	defaultRefresh = 5 * time.Second
	// defaultStatsRefresh is how often the expensive stats reload. They scan
	// the journal, so they run far less often than the summary.
	defaultStatsRefresh = 30 * time.Second
	// defaultBackupRefresh is how often the S3 backup check reloads. The
	// newest dump only changes once a day, so hammering S3 every stats
	// refresh would be pure noise; this is slow on purpose.
	defaultBackupRefresh = 10 * time.Minute
)

var (
	titleStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	labelStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	goodStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	badStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	warnStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	dimStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	selectedStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("231")).Background(lipgloss.Color("238"))
	panelStyle    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
)

// Source provides snapshots, slower stats, the S3 backup check, and
// streaming logs. collect.Collector implements it; tests substitute fakes.
type Source interface {
	Snapshot(ctx context.Context) (collect.Snapshot, error)
	Stats(ctx context.Context) (collect.Stats, error)
	Backup(ctx context.Context) (collect.Backup, error)
	Updates(ctx context.Context) ([]string, error)
	RefreshUpdates(ctx context.Context) ([]string, error)
	StreamLogs(ctx context.Context, unit string, lines int) (io.ReadCloser, error)
	StreamDeploy(ctx context.Context) (io.ReadCloser, error)
	StreamReboot(ctx context.Context) (io.ReadCloser, error)
	StreamUpgrade(ctx context.Context) (io.ReadCloser, error)
	StreamNginxErrors(ctx context.Context, lines int) (io.ReadCloser, error)
}

// Model is the bubbletea model for the monitor.
type Model struct {
	source       Source
	ctx          context.Context
	refreshEvery time.Duration
	statsEvery   time.Duration
	backupEvery  time.Duration

	snap    collect.Snapshot
	err     error
	loading bool

	stats        collect.Stats
	statsErr     error
	statsLoading bool

	backup        collect.Backup
	backupErr     error
	backupLoading bool

	updates        []string
	updatesErr     error
	updatesLoading bool
	// updatesRefreshing is set while r is refreshing the package lists, so
	// the header can say "refreshing" rather than "checking".
	updatesRefreshing bool
	updatesY          int

	width, height int
	selected      int

	mode           mode
	logUnit        string
	logTitle       string
	logDeploy      bool
	logReboot      bool
	logUpgrade     bool
	confirmReboot  bool
	confirmUpgrade bool
	logLines       []string
	logErr         error
	logStreamOn    bool
	logDone        bool
	logFollow      bool
	logY           int
	logX           int

	logGen    int
	logCh     chan logItem
	logCancel context.CancelFunc
}

// New builds a Model bound to the given source. refresh is how often the
// summary reloads itself; statsRefresh is the slower cadence for traffic and
// other expensive-to-gather numbers; backupRefresh is the slowest cadence,
// for the S3 backup check. Values <= 0 use defaults.
func New(ctx context.Context, source Source, refresh, statsRefresh, backupRefresh time.Duration) Model {
	if refresh <= 0 {
		refresh = defaultRefresh
	}
	if statsRefresh <= 0 {
		statsRefresh = defaultStatsRefresh
	}
	if backupRefresh <= 0 {
		backupRefresh = defaultBackupRefresh
	}
	return Model{
		source:        source,
		ctx:           ctx,
		refreshEvery:  refresh,
		statsEvery:    statsRefresh,
		backupEvery:   backupRefresh,
		loading:       true,
		statsLoading:  true,
		backupLoading: true,
		logFollow:     true,
	}
}

// snapshotMsg carries a fresh snapshot (or a collection error).
type snapshotMsg struct {
	snap collect.Snapshot
	err  error
}

// logItem is one piece of stream output: a journal line or the terminal
// read error.
type logItem struct {
	line string
	err  error
}

// logStreamStartMsg signals that a follow stream has been established.
type logStreamStartMsg struct {
	unit   string
	gen    int
	ch     chan logItem
	cancel context.CancelFunc
	err    error
}

// logLineMsg is a single new journal line.
type logLineMsg struct {
	unit string
	gen  int
	line string
}

// logStreamEndMsg signals that the follow stream has finished.
type logStreamEndMsg struct {
	unit string
	gen  int
	err  error
}

// tickMsg triggers a periodic refresh.
type tickMsg time.Time

// statsMsg carries fresh traffic/health numbers (or a collection error).
type statsMsg struct {
	stats collect.Stats
	err   error
}

// statsTickMsg triggers a periodic stats refresh.
type statsTickMsg time.Time

// backupMsg carries the newest backup (or a collection error).
type backupMsg struct {
	backup collect.Backup
	err    error
}

// backupTickMsg triggers a periodic backup refresh.
type backupTickMsg time.Time

// updatesMsg carries the upgradable package lines (or a collection error).
type updatesMsg struct {
	lines []string
	err   error
}

func (m Model) load() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()
		snap, err := m.source.Snapshot(ctx)
		return snapshotMsg{snap: snap, err: err}
	}
}

func (m Model) loadStats() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 60*time.Second)
		defer cancel()
		stats, err := m.source.Stats(ctx)
		return statsMsg{stats: stats, err: err}
	}
}

func (m Model) loadBackup() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()
		backup, err := m.source.Backup(ctx)
		return backupMsg{backup: backup, err: err}
	}
}

func (m Model) loadUpdates(refresh bool) tea.Cmd {
	return func() tea.Msg {
		timeout := 30 * time.Second
		var lines []string
		var err error
		if refresh {
			// apt update hits the network, so it gets a longer leash.
			timeout = 60 * time.Second
			ctx, cancel := context.WithTimeout(m.ctx, timeout)
			defer cancel()
			lines, err = m.source.RefreshUpdates(ctx)
		} else {
			ctx, cancel := context.WithTimeout(m.ctx, timeout)
			defer cancel()
			lines, err = m.source.Updates(ctx)
		}
		return updatesMsg{lines: lines, err: err}
	}
}

func (m Model) statsTick() tea.Cmd {
	return tea.Tick(m.statsEvery, func(t time.Time) tea.Msg { return statsTickMsg(t) })
}

func (m Model) backupTick() tea.Cmd {
	return tea.Tick(m.backupEvery, func(t time.Time) tea.Msg { return backupTickMsg(t) })
}

// openStream starts a long-lived command and returns a message carrying the
// channel and cancel function once the process is running.
func (m Model) openStream(gen int, unit string, open func(context.Context) (io.ReadCloser, error)) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithCancel(context.Background())
		rc, err := open(ctx)
		if err != nil {
			cancel()
			return logStreamStartMsg{unit: unit, gen: gen, err: err}
		}
		ch := make(chan logItem, channelDepth)
		go func() {
			defer close(ch)
			defer cancel()
			scanner := bufio.NewScanner(rc)
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for scanner.Scan() {
				select {
				case ch <- logItem{line: scanner.Text()}:
				case <-ctx.Done():
					_ = rc.Close()
					return
				}
			}
			scanErr := scanner.Err()
			// Close reports the command's exit status, which lets the UI tell a
			// clean finish from a crash. A cancelled stream is not a failure.
			exitErr := rc.Close()
			if ctx.Err() != nil {
				return
			}
			if err := errors.Join(scanErr, exitErr); err != nil {
				select {
				case ch <- logItem{err: err}:
				case <-ctx.Done():
				}
			}
		}()
		return logStreamStartMsg{unit: unit, gen: gen, ch: ch, cancel: cancel}
	}
}

// openLogStream starts `journalctl -f` for the unit.
func (m Model) openLogStream(unit string, gen int) tea.Cmd {
	source := m.source
	return m.openStream(gen, unit, func(ctx context.Context) (io.ReadCloser, error) {
		return source.StreamLogs(ctx, unit, logBacklog)
	})
}

// openDeployStream runs the app's pull-and-release script.
func (m Model) openDeployStream(gen int) tea.Cmd {
	source := m.source
	return m.openStream(gen, "deploy", func(ctx context.Context) (io.ReadCloser, error) {
		return source.StreamDeploy(ctx)
	})
}

// openRebootStream dispatches the reboot and follows its progress.
func (m Model) openRebootStream(gen int) tea.Cmd {
	source := m.source
	return m.openStream(gen, "reboot", func(ctx context.Context) (io.ReadCloser, error) {
		return source.StreamReboot(ctx)
	})
}

// openUpgradeStream runs rustup update and the apt full-upgrade.
func (m Model) openUpgradeStream(gen int) tea.Cmd {
	source := m.source
	return m.openStream(gen, "upgrade", func(ctx context.Context) (io.ReadCloser, error) {
		return source.StreamUpgrade(ctx)
	})
}

// openNginxErrorStream tails the filtered nginx error log.
func (m Model) openNginxErrorStream(gen int) tea.Cmd {
	source := m.source
	return m.openStream(gen, "nginx", func(ctx context.Context) (io.ReadCloser, error) {
		return source.StreamNginxErrors(ctx, logBacklog)
	})
}

func waitForLogLine(ch chan logItem, unit string, gen int) tea.Cmd {
	return func() tea.Msg {
		item, ok := <-ch
		if !ok {
			return logStreamEndMsg{unit: unit, gen: gen}
		}
		if item.err != nil {
			return logStreamEndMsg{unit: unit, gen: gen, err: item.err}
		}
		return logLineMsg{unit: unit, gen: gen, line: item.line}
	}
}

func (m Model) tick() tea.Cmd {
	return tea.Tick(m.refreshEvery, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// Init kicks off the first loads and the refresh timers.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.load(), m.loadStats(), m.loadBackup(), m.tick(), m.statsTick(), m.backupTick())
}

// Update handles messages.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case snapshotMsg:
		m.loading = false
		m.err = msg.err
		if msg.err == nil {
			m.snap = msg.snap
		}
		if n := len(m.snap.Services); m.selected >= n {
			m.selected = max(n-1, 0)
		}
		return m, nil

	case logStreamStartMsg:
		if msg.gen != m.logGen {
			if msg.cancel != nil {
				msg.cancel()
			}
			return m, nil
		}
		if msg.err != nil {
			m.logStreamOn = false
			m.logDone = true
			m.logErr = msg.err
			return m, nil
		}
		m.logErr = nil
		m.logDone = false
		m.logStreamOn = true
		m.logCh = msg.ch
		m.logCancel = msg.cancel
		return m, waitForLogLine(msg.ch, msg.unit, msg.gen)

	case logLineMsg:
		if msg.gen != m.logGen {
			return m, nil
		}
		m.logLines = append(m.logLines, msg.line)
		if len(m.logLines) > maxLogLines {
			m.logLines = m.logLines[len(m.logLines)-maxLogLines:]
		}
		return m, waitForLogLine(m.logCh, msg.unit, msg.gen)

	case logStreamEndMsg:
		if msg.gen != m.logGen {
			return m, nil
		}
		m.logStreamOn = false
		m.logDone = true
		m.logCh = nil
		if msg.err != nil {
			m.logErr = msg.err
		}
		return m, nil

	case tickMsg:
		// Skip a tick if a load is still in flight, so a slow ssh call can't
		// pile up overlapping requests.
		if m.loading {
			return m, m.tick()
		}
		m.loading = true
		return m, tea.Batch(m.load(), m.tick())

	case statsMsg:
		m.statsLoading = false
		m.statsErr = msg.err
		if msg.err == nil {
			m.stats = msg.stats
		}
		return m, nil

	case statsTickMsg:
		if m.statsLoading {
			return m, m.statsTick()
		}
		m.statsLoading = true
		return m, tea.Batch(m.loadStats(), m.statsTick())

	case backupMsg:
		m.backupLoading = false
		m.backupErr = msg.err
		if msg.err == nil {
			m.backup = msg.backup
		}
		return m, nil

	case backupTickMsg:
		if m.backupLoading {
			return m, m.backupTick()
		}
		m.backupLoading = true
		return m, tea.Batch(m.loadBackup(), m.backupTick())

	case updatesMsg:
		m.updatesLoading = false
		m.updatesRefreshing = false
		m.updatesErr = msg.err
		m.updates = msg.lines
		m.updatesY = 0
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m *Model) stopLogStream() {
	if m.logCancel != nil {
		m.logCancel()
		m.logCancel = nil
	}
	m.logCh = nil
	m.logStreamOn = false
}

// resetLogPane clears the log pane for a new stream: unit and title identify
// it. Callers set logDeploy, logReboot, or logUpgrade right after, since only
// they know which mutating stream they are opening.
func (m *Model) resetLogPane(unit, title string) {
	m.stopLogStream()
	m.logGen++
	m.mode = modeLogs
	m.logUnit = unit
	m.logTitle = title
	m.logDeploy = false
	m.logReboot = false
	m.logUpgrade = false
	m.logLines = nil
	m.logErr = nil
	m.logDone = false
	m.logFollow = true
	m.logY = 0
	m.logX = 0
}

func (m *Model) openUnit(unit string) tea.Cmd {
	m.resetLogPane(unit, "logs: "+unit)
	return m.openLogStream(unit, m.logGen)
}

// startDeploy begins the mutating deploy stream in the log pane. It is only
// reached after the user confirms, and closing the view cancels it.
func (m *Model) startDeploy() tea.Cmd {
	m.resetLogPane("deploy", "deploy: seasoning")
	m.logDeploy = true
	return m.openDeployStream(m.logGen)
}

// startReboot begins the reboot and its wait-for-recovery loop in the log
// pane. It is only reached after the user confirms. Closing the view stops
// waiting, but the reboot itself cannot be cancelled.
func (m *Model) startReboot() tea.Cmd {
	m.resetLogPane("reboot", "reboot")
	m.logReboot = true
	return m.openRebootStream(m.logGen)
}

// startUpgrade begins the upgrade stream (rustup update, then apt
// full-upgrade) in the log pane. It is only
// reached after the user confirms. Closing the view cancels the stream, but
// apt on the remote side may keep running and finish on its own.
func (m *Model) startUpgrade() tea.Cmd {
	m.resetLogPane("upgrade", "upgrade: apt + rustup")
	m.logUpgrade = true
	return m.openUpgradeStream(m.logGen)
}

// openNginxErrors streams the filtered nginx error log in the log pane. It is
// the drilldown for the nginx line in the stats panel.
func (m *Model) openNginxErrors() tea.Cmd {
	m.resetLogPane("nginx", "errors: nginx")
	return m.openNginxErrorStream(m.logGen)
}

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, tea.Quit
	}

	if m.mode == modeLogs {
		switch key {
		case "q", "esc", "backspace":
			m.stopLogStream()
			m.mode = modeSummary
		case "up", "k":
			if m.logFollow {
				m.logFollow = false
				m.logY = max(m.tailStart()-1, 0)
			} else if m.logY > 0 {
				m.logY--
			}
		case "down", "j":
			if !m.logFollow {
				m.logY++
				if m.logY >= m.tailStart() {
					m.logFollow = true
				}
			}
		case "left", "h":
			if m.logX >= scrollStep {
				m.logX -= scrollStep
			} else {
				m.logX = 0
			}
		case "right", "l":
			m.logX += scrollStep
		case "g":
			m.logFollow = false
			m.logY = 0
		case "G", "f":
			m.logFollow = true
		case "r":
			// "nginx" and "deploy" are pane identities, not systemd units, so
			// restarting must reopen their streams rather than journalctl.
			switch {
			case m.logDeploy:
				return m, m.startDeploy()
			case m.logReboot:
				// Restarting a reboot would reboot the host again, so r does
				// nothing here.
				return m, nil
			case m.logUpgrade:
				// Restarting the upgrade could run a second apt while the
				// first is still holding dpkg's locks, so r does nothing here.
				return m, nil
			case m.logUnit == "nginx":
				return m, m.openNginxErrors()
			default:
				return m, m.openUnit(m.logUnit)
			}
		}
		m.clampLog()
		return m, nil
	}

	if m.mode == modeUpdates {
		switch key {
		case "q", "esc", "backspace":
			m.mode = modeSummary
		case "up", "k":
			if m.updatesY > 0 {
				m.updatesY--
			}
		case "down", "j":
			m.updatesY++
			m.clampUpdates()
		case "g":
			m.updatesY = 0
		case "G":
			m.updatesY = max(len(m.updates)-m.updatesVisible(), 0)
		case "r":
			if !m.updatesLoading {
				m.updatesLoading = true
				m.updatesRefreshing = true
				return m, m.loadUpdates(true)
			}
		case "y":
			if len(m.updates) > 0 {
				m.mode = modeConfirm
				m.confirmUpgrade = true
			}
		}
		return m, nil
	}

	if m.mode == modeConfirm {
		switch key {
		case "y", "enter":
			if m.confirmReboot {
				return m, m.startReboot()
			}
			if m.confirmUpgrade {
				return m, m.startUpgrade()
			}
			return m, m.startDeploy()
		case "n", "q", "esc", "backspace":
			m.mode = modeSummary
		}
		return m, nil
	}

	switch key {
	case "q":
		return m, tea.Quit
	case "r":
		m.loading = true
		return m, m.load()
	case "up", "k":
		if m.selected > 0 {
			m.selected--
		}
	case "down", "j":
		if m.selected < len(m.snap.Services)-1 {
			m.selected++
		}
	case "e":
		return m, m.openNginxErrors()
	case "d":
		if m.selected < len(m.snap.Services) && m.snap.Services[m.selected].IsApp() {
			m.mode = modeConfirm
			m.confirmReboot = false
		}
	case "R":
		m.mode = modeConfirm
		m.confirmReboot = true
	case "U":
		m.mode = modeUpdates
		m.updatesY = 0
		m.logX = 0
		if !m.updatesLoading {
			m.updatesLoading = true
			m.updatesRefreshing = false
			return m, m.loadUpdates(false)
		}
	case "enter":
		if len(m.snap.Services) == 0 {
			return m, nil
		}
		return m, m.openUnit(m.snap.Services[m.selected].Unit)
	}
	return m, nil
}

// View renders the current screen.
func (m Model) View() tea.View {
	var content string
	switch m.mode {
	case modeLogs:
		content = m.viewLogs()
	case modeConfirm:
		content = m.viewConfirm()
	case modeUpdates:
		content = m.viewUpdates()
	default:
		content = m.viewSummary()
	}
	v := tea.NewView(content)
	v.AltScreen = true
	v.ProgressBar = m.progressBar()
	return v
}

// viewConfirm asks the user to approve a mutating action.
func (m Model) viewConfirm() string {
	var b strings.Builder
	if m.confirmReboot {
		b.WriteString(titleStyle.Render("reboot the pi?"))
		b.WriteString("\n\n")
		b.WriteString(warnStyle.Render("Reboots the whole host. The monitor will wait for it to come back and report how long it took."))
		b.WriteString("\n\n")
		b.WriteString(labelStyle.Render("command"))
		b.WriteString("\n")
		b.WriteString(dimStyle.Render("  " + collect.RebootCommand))
		b.WriteString("\n\n")
		b.WriteString(dimStyle.Render("requires passwordless sudo for shutdown on the pi"))
		b.WriteString("\n\n")
		b.WriteString(dimStyle.Render("y confirm  n cancel"))
		return b.String()
	}
	if m.confirmUpgrade {
		b.WriteString(titleStyle.Render(fmt.Sprintf("upgrade %d packages?", len(m.updates))))
		b.WriteString("\n\n")
		b.WriteString(warnStyle.Render("Runs rustup update and then apt full-upgrade on the host, applying every available upgrade. This can install, remove, and reconfigure packages."))
		b.WriteString("\n\n")
		b.WriteString(labelStyle.Render("command"))
		b.WriteString("\n")
		b.WriteString(dimStyle.Render("  " + collect.UpgradeCommand))
		b.WriteString("\n\n")
		b.WriteString(dimStyle.Render("y confirm  n cancel"))
		return b.String()
	}
	b.WriteString(titleStyle.Render("deploy seasoning?"))
	b.WriteString("\n\n")
	b.WriteString(warnStyle.Render("Updates the app checkout, runs migrations, and restarts the Rails service."))
	b.WriteString("\n\n")
	b.WriteString(labelStyle.Render("command"))
	b.WriteString("\n")
	b.WriteString(dimStyle.Render("  " + collect.DeployCommand))
	b.WriteString("\n\n")
	b.WriteString(dimStyle.Render("y confirm  n cancel"))
	return b.String()
}

// busy reports whether any background work is in flight.
func (m Model) busy() bool {
	if m.loading || m.statsLoading || m.updatesLoading {
		return true
	}
	// Opening or restarting a log stream counts as connecting until the
	// stream reports back. A finished stream is no longer busy.
	return m.mode == modeLogs && !m.logStreamOn && !m.logDone && m.logErr == nil
}

// progressBar drives the terminal's native progress indicator (OSC 9;4, shown
// by Ghostty 1.2+ and others). It is indeterminate, and nil when idle so the
// bar clears.
func (m Model) progressBar() *tea.ProgressBar {
	if !m.busy() {
		return nil
	}
	return tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
}

func (m Model) viewSummary() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("seasoning-monitor"))
	if !m.snap.CollectedAt.IsZero() {
		b.WriteString(dimStyle.Render("  updated " + m.snap.CollectedAt.Format("15:04:05")))
	}
	b.WriteString("\n\n")

	if m.err != nil {
		b.WriteString(badStyle.Render("error: " + m.err.Error()))
		b.WriteString("\n\n")
	}

	b.WriteString(m.viewMetrics())
	b.WriteString("\n")
	b.WriteString(m.viewStats())
	b.WriteString("\n\n")
	b.WriteString(labelStyle.Render("services"))
	b.WriteString("\n")

	if len(m.snap.Services) == 0 {
		b.WriteString(dimStyle.Render("  (none found)"))
		b.WriteString("\n")
	}
	for i, s := range m.snap.Services {
		line := m.renderTarget(s)
		if i == m.selected {
			line = selectedStyle.Render(line)
		}
		b.WriteString(line)
		b.WriteString("\n")
	}

	b.WriteString("\n")
	hint := "j/k move  enter logs  e errors  U updates  R reboot  r refresh  q quit"
	if m.selected < len(m.snap.Services) && m.snap.Services[m.selected].IsApp() {
		hint = "j/k move  enter logs  e errors  d deploy  U updates  R reboot  r refresh  q quit"
	}
	b.WriteString(dimStyle.Render(hint))
	return b.String()
}

func (m Model) viewMetrics() string {
	var lines []string
	lines = append(lines, metricLine("disk", m.diskText(), m.diskStyle()))
	lines = append(lines, metricLine("mem", m.memText(), m.memStyle()))
	lines = append(lines, metricLine("load", m.loadText(), m.loadStyle()))
	lines = append(lines, metricLine("temp", m.tempText(), m.tempStyle()))
	if m.snap.Uptime != "" {
		lines = append(lines, metricLine("uptime", m.snap.Uptime, goodStyle))
	}
	return panelStyle.Render(strings.Join(lines, "\n"))
}

// viewUpdates shows the upgradable package lines from `apt list
// --upgradable`, verbatim, with the count in the header. The lines are
// treated as opaque text: nothing is parsed out of them.
func (m Model) viewUpdates() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("apt updates"))
	switch {
	case m.updatesErr != nil:
		b.WriteString("  ")
		b.WriteString(badStyle.Render("● failed"))
	case m.updatesLoading && m.updatesRefreshing:
		b.WriteString("  ")
		b.WriteString(dimStyle.Render("refreshing"))
	case m.updatesLoading:
		b.WriteString("  ")
		b.WriteString(dimStyle.Render("checking"))
	case len(m.updates) == 0:
		b.WriteString("  ")
		b.WriteString(goodStyle.Render("● up to date"))
	default:
		b.WriteString("  ")
		b.WriteString(warnStyle.Render(fmt.Sprintf("● %d upgradable", len(m.updates))))
	}
	b.WriteString("\n\n")

	switch {
	case m.updatesErr != nil:
		b.WriteString(badStyle.Render(m.updatesErr.Error()))
		b.WriteString("\n")
	case m.updatesLoading && len(m.updates) == 0:
		if m.updatesRefreshing {
			b.WriteString(dimStyle.Render("(refreshing package lists over the network)"))
		} else {
			b.WriteString(dimStyle.Render("(checking for upgradable packages)"))
		}
		b.WriteString("\n")
	case len(m.updates) == 0:
		b.WriteString(goodStyle.Render("everything is up to date"))
		b.WriteString("\n")
	default:
		start := m.updatesY
		end := min(start+m.updatesVisible(), len(m.updates))
		for _, line := range m.updates[start:end] {
			b.WriteString(m.sliceLine(line))
			b.WriteString("\n")
		}
		if hidden := len(m.updates) - end; hidden > 0 {
			b.WriteString(dimStyle.Render(fmt.Sprintf("(%d more below)", hidden)))
			b.WriteString("\n")
		}
	}

	b.WriteString("\n")
	b.WriteString(dimStyle.Render("j/k scroll  g/G top/bottom  r refresh  y upgrade  esc back  q quit"))
	return b.String()
}

// updatesVisible is how many upgrade lines fit between the header and the
// hint line.
func (m Model) updatesVisible() int {
	visible := m.height - 6
	if visible < 1 {
		return 20
	}
	return visible
}

// clampUpdates keeps the scroll offset inside the list.
func (m *Model) clampUpdates() {
	maxStart := max(len(m.updates)-m.updatesVisible(), 0)
	if m.updatesY > maxStart {
		m.updatesY = maxStart
	}
	if m.updatesY < 0 {
		m.updatesY = 0
	}
}

func (m Model) viewStats() string {
	if m.statsErr != nil {
		return panelStyle.Render(badStyle.Render("stats error: " + m.statsErr.Error()))
	}
	if (m.statsLoading && m.stats.Traffic.Requests == 0) || (m.backupLoading && !m.backup.OK) {
		return panelStyle.Render(dimStyle.Render("gathering traffic & health..."))
	}

	t := m.stats.Traffic
	now := m.snap.CollectedAt

	trafficStyle := goodStyle
	if t.S5xx > 0 {
		trafficStyle = badStyle
	}

	var lines []string
	lines = append(lines, statsLine("traffic", humanCount(t.Requests)+" requests (24h)", trafficStyle))
	breakdown := fmt.Sprintf("2xx %d · 3xx %d · 4xx %d · 5xx %d", t.S2xx, t.S3xx, t.S4xx, t.S5xx)
	lines = append(lines, statsLine("", breakdown, trafficStyle))

	failedValue := "0 units"
	failedStyle := goodStyle
	if n := len(m.stats.FailedUnits); n > 0 {
		failedValue = fmt.Sprintf("%d: %s", n, strings.Join(m.stats.FailedUnits, ", "))
		failedStyle = badStyle
	}
	lines = append(lines, statsLine("failed", failedValue, failedStyle))

	if m.stats.Database.OK {
		value := fmt.Sprintf("%s · %d conns", m.stats.Database.Size, m.stats.Database.Connections)
		lines = append(lines, statsLine("postgres", value, goodStyle))
	} else {
		lines = append(lines, statsLine("postgres", "unavailable", badStyle))
	}

	lines = append(lines, statsLine("backup", m.backupText(now), m.backupStyle(now)))
	lines = append(lines, statsLine("nginx", m.stats.Nginx.Summary(now), m.nginxStyle(now)))

	return panelStyle.Render(strings.Join(lines, "\n"))
}

// nginxRecent is how fresh an nginx error must be to count as an active
// problem; older errors are worth noting but not alarming.
const nginxRecent = 15 * time.Minute

func (m Model) nginxStyle(now time.Time) lipgloss.Style {
	n := m.stats.Nginx
	if n.Count == 0 {
		return goodStyle
	}
	if n.LastOK && now.Sub(n.LastAt) <= nginxRecent {
		return badStyle
	}
	return warnStyle
}

func (m Model) backupText(now time.Time) string {
	if m.backupErr != nil {
		return "unavailable"
	}
	b := m.backup
	if !b.OK {
		return "none found in 7 days"
	}
	text := humanDuration(now.Sub(b.At)) + " ago"
	if b.FromS3 {
		text += fmt.Sprintf(" · %s · s3", humanBytes(b.Size))
	}
	return text
}

func (m Model) backupStyle(now time.Time) lipgloss.Style {
	b := m.backup
	if m.backupErr != nil || !b.OK || b.Stale(now) {
		return badStyle
	}
	return goodStyle
}

func statsLine(name, value string, style lipgloss.Style) string {
	return fmt.Sprintf("%s %s", labelStyle.Width(8).Render(name), style.Render(value))
}

func metricLine(name, value string, style lipgloss.Style) string {
	return fmt.Sprintf("%s %s", labelStyle.Width(7).Render(name), style.Render(value))
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// humanCount formats n with thousands separators.
func humanCount(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	digits := strconv.Itoa(n)
	var out strings.Builder
	if neg {
		out.WriteByte('-')
	}
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteByte(byte(c))
	}
	return out.String()
}

// humanBytes renders a dump size the way ls -lh would, so "12.3 MB" reads as
// one glance instead of eight digits.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	size := float64(n)
	var suffix string
	for _, suffix = range []string{"KB", "MB", "GB"} {
		size /= unit
		if size < unit {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", size, suffix)
}

func (m Model) diskText() string {
	if m.snap.Disk.Mount == "" {
		return "unknown"
	}
	return fmt.Sprintf("%d%% used (%s free on %s)", m.snap.Disk.Percent, m.snap.Disk.Avail, m.snap.Disk.Mount)
}

func (m Model) diskStyle() lipgloss.Style {
	return threshold(m.snap.Disk.Percent, 80, 90)
}

func (m Model) memText() string {
	mem := m.snap.Mem
	if mem.TotalMB == 0 {
		return "unknown"
	}
	pct := mem.UsedMB * 100 / mem.TotalMB
	return fmt.Sprintf("%d%% used (%d/%d MB, %d MB available)", pct, mem.UsedMB, mem.TotalMB, mem.AvailableMB)
}

func (m Model) memStyle() lipgloss.Style {
	mem := m.snap.Mem
	if mem.TotalMB == 0 {
		return dimStyle
	}
	return threshold(mem.UsedMB*100/mem.TotalMB, 80, 90)
}

func (m Model) loadText() string {
	l := m.snap.Load
	if l.NProc == 0 {
		return "unknown"
	}
	return fmt.Sprintf("%.2f %.2f %.2f (%d cpus)", l.One, l.Five, l.Fifteen, l.NProc)
}

func (m Model) loadStyle() lipgloss.Style {
	l := m.snap.Load
	if l.NProc == 0 {
		return dimStyle
	}
	ratio := l.One / float64(l.NProc)
	switch {
	case ratio >= 1.0:
		return badStyle
	case ratio >= 0.7:
		return warnStyle
	default:
		return goodStyle
	}
}

func (m Model) tempText() string {
	if !m.snap.TempOK {
		return "unknown"
	}
	return fmt.Sprintf("%.1fF", m.snap.TempF())
}

func (m Model) tempStyle() lipgloss.Style {
	if !m.snap.TempOK {
		return dimStyle
	}
	switch {
	case m.snap.TempC >= 80:
		return badStyle
	case m.snap.TempC >= 70:
		return warnStyle
	default:
		return goodStyle
	}
}

func (m Model) renderTarget(s collect.Service) string {
	label := s.Label()

	if s.Missing() {
		return fmt.Sprintf(" %s %-22s %s", dimStyle.Render("●"), label, dimStyle.Render("not installed"))
	}
	if s.Running() {
		return fmt.Sprintf(" %s %-22s %s", goodStyle.Render("●"), label, goodStyle.Render("running"))
	}
	if s.OK() {
		if s.Timer != nil {
			if rel := s.Timer.Relative(m.snap.CollectedAt); rel != "" {
				style := goodStyle
				if s.Timer.Overdue(m.snap.CollectedAt) {
					style = warnStyle
				}
				return fmt.Sprintf(" %s %-22s %s", style.Render("●"), label, style.Render("success  ·  "+rel))
			}
		}
		detail := "success"
		if s.ExitTime != "" {
			detail += "  " + s.ExitTime
		}
		return fmt.Sprintf(" %s %-22s %s", goodStyle.Render("●"), label, goodStyle.Render(detail))
	}

	status := s.Result
	if status == "" {
		status = "unknown"
	}
	detail := status
	if s.ExitStatus > 0 {
		detail = fmt.Sprintf("%s (exit %d)", status, s.ExitStatus)
	}
	if s.Timer != nil {
		if rel := s.Timer.Relative(m.snap.CollectedAt); rel != "" {
			detail += "  ·  " + rel
		}
	} else if s.ExitTime != "" {
		detail += "  " + dimStyle.Render(s.ExitTime)
	}
	return fmt.Sprintf(" %s %-22s %s", badStyle.Render("●"), label, badStyle.Render(detail))
}

func (m Model) viewLogs() string {
	var b strings.Builder
	title := m.logTitle
	if title == "" {
		title = "logs: " + m.logUnit
	}
	b.WriteString(titleStyle.Render(title))
	switch {
	case m.logErr != nil:
		b.WriteString("  ")
		b.WriteString(badStyle.Render("● failed"))
	case m.logStreamOn:
		b.WriteString("  ")
		b.WriteString(goodStyle.Render("● live"))
	case m.logDone:
		b.WriteString("  ")
		b.WriteString(goodStyle.Render("● done"))
	default:
		b.WriteString("  ")
		b.WriteString(dimStyle.Render("connecting"))
	}
	if m.logX > 0 {
		b.WriteString(dimStyle.Render(fmt.Sprintf("  col %d+", m.logX)))
	}
	b.WriteString("\n\n")

	start := m.viewStart()
	end := min(start+m.visibleLines(), len(m.logLines))
	for _, line := range m.logLines[start:end] {
		b.WriteString(m.sliceLine(line))
		b.WriteString("\n")
	}
	if len(m.logLines) == 0 && !m.logDone && m.logErr == nil {
		if m.logStreamOn {
			b.WriteString(dimStyle.Render("(waiting for output)"))
		} else {
			b.WriteString(dimStyle.Render("(connecting)"))
		}
	}

	b.WriteString("\n")
	if status := m.streamStatus(); status != "" {
		b.WriteString(status)
		b.WriteString("\n")
	}
	b.WriteString(dimStyle.Render("j/k scroll  h/l pan  g/G top/bottom  r restart  esc back  q quit"))
	return b.String()
}

// streamStatus is the loud end-of-stream banner: it tells the user whether the
// command finished cleanly or failed, so a completed run can't be mistaken for
// one still working.
func (m Model) streamStatus() string {
	what := "stream"
	if m.logDeploy {
		what = "deploy"
	} else if m.logReboot {
		what = "reboot"
	} else if m.logUpgrade {
		what = "upgrade"
	}
	switch {
	case m.logErr != nil:
		return badStyle.Render(fmt.Sprintf("%s failed: %s", what, m.logErr))
	case m.logDone:
		return goodStyle.Render(what + " finished successfully  ·  esc to close")
	}
	return ""
}

func (m Model) visibleLines() int {
	visible := m.height - 6
	if visible < 1 {
		return 20
	}
	return visible
}

// tailStart is the first line shown when following the bottom of the log.
func (m Model) tailStart() int {
	start := len(m.logLines) - m.visibleLines()
	if start < 0 {
		return 0
	}
	return start
}

func (m Model) viewStart() int {
	if m.logFollow {
		return m.tailStart()
	}
	start := min(m.logY, len(m.logLines)-1)
	if start < 0 {
		return 0
	}
	return start
}

// sliceLine applies the current horizontal offset and clips to the viewport.
func (m Model) sliceLine(line string) string {
	runes := []rune(line)
	if m.logX >= len(runes) {
		return ""
	}
	runes = runes[m.logX:]

	width := m.width
	if width <= 0 {
		width = 200
	}
	if len(runes) > width {
		runes = runes[:width]
	}
	return string(runes)
}

// clampLog keeps the horizontal offset inside the content.
func (m *Model) clampLog() {
	maxWidth := 0
	for _, line := range m.logLines {
		if w := len([]rune(line)); w > maxWidth {
			maxWidth = w
		}
	}
	if m.logX > maxWidth {
		m.logX = maxWidth
	}
	if m.logX < 0 {
		m.logX = 0
	}
}

func threshold(value, warn, bad int) lipgloss.Style {
	switch {
	case value >= bad:
		return badStyle
	case value >= warn:
		return warnStyle
	default:
		return goodStyle
	}
}
