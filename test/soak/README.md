# Soak test

The soak test runs many sessions with the terminal engine inside holder processes for a long time while it disrupts
them, and checks wisp's guarantees the whole time. It runs on Linux, on a machine with many cores, never on a laptop.

## What it does

The driver sets up an isolated realm (its own home, XDG, and runtime directories under the run directory), starts
`wisp daemon run` from the realm's own copy of the binary, and starts the sessions in fixed proportions:

| Kind | Program | Checked |
| --- | --- | --- |
| `steady`, `rec` | generator printing sequence-numbered lines at 2 to 150 lines a second; `rec` also records to a file | every line arrives once through an attach stream; the screen shows consecutive lines; `rec`: every line is in the recording once, across rotated segments |
| `flood` | generator with floods of 50,000 to 400,000 lines | as above; floods may cause gaps, which must be reported |
| `exit` | generator that exits with a known code after a few thousand lines | the exit status, then a respawn |
| `shell`, `lock` | `/bin/sh -i` | every typed command is echoed and runs; `lock`: locked and unlocked, with each client allowed only what the lock permits |
| `tui` | full-screen helper in the alternate screen | after every key or resize, the whole screen equals the frame it drew |

An attach stream follows every generator and TUI. It detaches and resumes by offset at random, and after every
manager kill. Output must continue exactly at the offset applied; only a `reset` may skip ahead, and the bytes it
skips are counted as reported gaps.

Disruptions run one at a time, about every `-chaos-every`: SIGKILL of the manager (restarted at once, after an
outage of 5 to 30 s, or killed again during its adoption), holder self-upgrades to the other build (sometimes with
the manager killed in the middle), SIGKILL of one holder (the session must become `lost` and its program end),
lock and daemon-token changes, recording rotations, and replacing sessions. After each one the driver checks every
session. Every 30 s it samples each process's resident memory, Go heap, and open descriptors from `GET /v1/daemon`
and `/proc`, and looks for processes of the run that belong to no session.

## Running

The default `-profile stress` runs 200 sessions per driver with ten times the output rates, attach churn, and
input of `-profile normal`, the realistic load, and disruptions every few seconds; run several drivers in separate
run directories at once to load more cores. On a 32-core machine, three drivers of 200 sessions keep about 21 cores
busy and four about 28; more overloads the machine, and then managers cannot adopt their holders in time. Explicit flags override the profile's values.

Build two wisp binaries from the same code with different version strings, and the driver:

```sh
B=/tmp/wisp-soak/bin
CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=soak-a" -o $B/wisp-a ./cmd/wisp
CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=soak-b" -o $B/wisp-b ./cmd/wisp
CGO_ENABLED=0 go build -trimpath -o $B/ ./test/soak/cmd/...
cd /tmp/wisp-soak && nohup $B/soak run -dir /tmp/wisp-soak/run1 -a $B/wisp-a -b $B/wisp-b \
  -sessions 60 -duration 15m > run1.out 2>&1 &
```

The run directory receives `summary.txt` and `summary.json` (counters, violations, memory figures), `memory.jsonl`
(one line per sample), and `logs/` (`violations.log`, `events.log`, `tolerated.log` for errors a disruption
explains, `manager.log`). The driver exits with 3 when it found violations.

To watch the manager's heap, build both wisp binaries with `-tags soakprof`: the manager then writes a heap profile
to `heap/` in the run directory every `SOAK_HEAPEVERY` (default 10m), for `go tool pprof -base`. `-calm D` ends the
chaos phase with D without manager kills, so one manager lives long enough to judge its memory.
