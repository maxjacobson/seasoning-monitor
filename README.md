# seasoning-monitor

A small TUI that watches the health of the Raspberry Pi that runs
[Seasoning](https://www.seasoning.tv). It shells out to `ssh pi` for read-only
diagnostics, so nothing needs to be installed on the Pi.

> [!NOTE]
> This is a vibecoded, just for fun little project. I am sure it is very
> imperfect in many ways, but it's kind of fun to be able to conjure things
> like this into existence.

## What it shows

- **Disk** usage on `/`
- **Memory** usage
- **Load average** and CPU count
- **CPU temperature** (`vcgencmd measure_temp`)
- **`seasoning*` systemd units** — discovered dynamically, each with its load
  state, active state, and last run result. The Rails app is listed first.
- **Each unit's schedule** — if a timer fires a unit, its row shows when it
  last ran and when it next will (e.g. `ran 23h ago · next in 17m`), turning
  amber if the next run is overdue. Timers are matched to the units they
  activate, so this scales to multiple timers.
- **Traffic (24h)** — how many requests Rails served (`Processing by` lines)
  and the 2xx/3xx/4xx/5xx breakdown. The breakdown turns red if any 5xx appear.
- **Health checks** — failed systemd units, Postgres size and connection count,
  how long ago the newest database backup was written (red if missing or
  older than 26h), and recent nginx `[crit]/[error]` lines. Press `e` to
  follow those nginx errors live, filtered to the same levels the count
  greps for.

Press `enter` on a row to follow its journal live (`journalctl -f`). New lines
stream in as they are written; the header shows `● live` until the stream ends.

## Usage

```sh
just                              # interactive TUI
just run                          # same thing
just list                         # show all recipes
just probe                        # raw snapshot as plain text, then exit
just once                         # one rendered summary, then exit
just logs seasoning-nightly       # follow a unit's journal in the terminal
just exec 'df -h'                 # run a read-only command over ssh, then exit
```

The same commands work through `go run .` with the flags `--probe`, `--once`,
`--logs <unit>`, `--exec '<cmd>'`, `--host <ssh-host>` (default `pi`),
`--refresh <duration>` (default `5s`), and `--stats-refresh <duration>`
(default `30s`).

The summary reloads itself every few seconds (see `--refresh`). Press `r` to
refresh on demand.

### Keys

| Key         | Action                          |
| ----------- | ------------------------------- |
| `j` / `k`   | move selection (or scroll logs) |
| `h` / `l`   | pan logs left/right             |
| `g` / `G`   | jump to top / bottom (follow)   |
| `enter`     | follow logs for the selected unit |
| `e`         | follow the nginx error log         |
| `d`         | deploy the app (app row, confirmed) |
| `U`         | apt updates view                     |
| `R`         | reboot the Pi (confirmed)         |
| `esc`       | back to the summary               |
| `r`         | refresh (or restart the log stream) |
| `q`         | quit                            |

The terminal's native progress bar (`OSC 9;4`) appears while data is loading and
clears when it's idle. Ghostty 1.2+ draws it; unsupported terminals just ignore
the sequence.

## How it works

Everything is gathered in a single `ssh` call that runs one batched shell
script and prints `@@SM:<section>@@` delimited output. The script is piped to
`sh` on the remote side over stdin, so the Pi's login shell (fish) doesn't
matter. Services are listed with `systemctl list-units 'seasoning*.service'`
rather than hardcoded names, and each is checked with `LoadState` so a unit
that isn't installed shows up as missing instead of falsely healthy
(`systemctl show` reports `Result=success` even for absent units). Timers come
from `systemctl list-timers --output=json` and are indexed by the unit they
activate, so a unit's schedule travels with its row. See
`internal/collect/collect.go` for the script and parser.

Logs are streamed, not polled: opening a unit starts `journalctl -f` over ssh,
a goroutine scans its output into a buffered channel, and bubbletea reads one
line at a time. Closing the view cancels the stream. See `internal/ui/ui.go`.

The nginx error view (`e`) is the same mechanism pointed at a different source:
`tail -f /var/log/nginx/error.log`, filtered to the error levels the health
checks count. See `internal/collect/collect.go`.

Rebooting (`R`) is the one command that touches the whole host: after a
confirmation it runs `sudo -n shutdown -r now`, then waits for the Pi to come
back by watching `/proc/sys/kernel/random/boot_id` change, and finally for
`seasoning.service` to report active, streaming one progress line per phase
into the log pane and reporting the total time to come back up. Closing the
view stops the waiting, not the reboot. It needs a sudoers rule on the Pi
granting the ssh user passwordless `shutdown`, since the ssh session is
non-interactive; otherwise the command fails fast with `sudo: a password is
required`. See `internal/collect/reboot.go`.

The updates view (`U`) runs `apt list --upgradable` — read-only, no sudo
needed — and shows the count with the raw apt lines, verbatim and scrollable.
Since that reads the package lists the host already cached, `r` refreshes
them first (`sudo apt update -qq`, network) and re-lists, so the count
reflects what the mirrors currently offer. Pressing `y` opens the usual
confirmation and then streams `sudo apt full-upgrade -y` into the log pane;
`-y` answers apt's prompt because the ssh session is non-interactive. The
lines are treated as unstructured text: the monitor counts them, but parses
nothing out of them. See `internal/collect/updates.go`.

The summary and the stats refresh on separate timers. Traffic is counted by
scanning the journal for the last 24 hours, which is the most expensive thing
we do (~0.6s on the Pi), so it runs every 30s while the summary runs every 5s.
See `internal/collect/stats.go`.

## Development

Common tasks live in the `justfile`. Run `just` to launch the TUI, or
`just list` to see everything.

```sh
just check    # formatting, vet, editor warnings, and tests
just lint     # gopls warnings (what the editor shows)
just test     # tests only
just fmt      # format
just build    # build the binary
just install  # install the binary onto PATH
```
