# Optid

Optid is a small Linux daemon that watches for resource contention, tries a
conservative change when contention persists, measures whether the change
helped, and undoes it if it did not. It is written in Go with no dependencies
beyond the standard library, and does not need systemd.

Most tuning tools apply settings and assume they work. Optid assumes they do not
until its own measurements say otherwise. **As shipped it changes nothing:**
dry-run is on and every policy is off.

## Quick start

```sh
make                      # build ./optid (Go 1.27 or newer)
make check                # gofmt, vet, tests, build
./optid monitor           # live metrics, no root
./optid --dry-run         # run the daemon without changing anything
./optid status            # in another terminal
```

## How it decides

1. **Observe.** Each cycle reads every `/proc` and `/sys` source once.
   Idle systems are polled every 10 s; kernel pressure-stall (PSI) triggers wake
   Optid early when stalls begin.
2. **Wait.** A policy acts only after its resource's PSI stays above `enter` for
   both `sustain` seconds and the whole baseline window.
3. **Check eligibility.** Each policy must explain why its change fits the
   current evidence, or why it does not.
4. **Try.** One trial runs at a time, so an effect has one possible cause. After a
   stabilisation period, Optid measures again.
5. **Judge.** It compares stall time from cumulative kernel counters. If the workload,
   CPU use or context-switch rate changed too much, the result is *inconclusive*.
   `nice` is judged by how long other processes wait for a CPU, because lowering a
   priority moves waiting around without reducing the system's total.
6. **Keep or undo.** Only *improved* changes stay, until PSI stays below `exit`.
   Neutral, regressed and inconclusive changes are rolled back.

### Control trials

Policies fire when pressure peaks, and peaks usually fade by themselves. A plain
before/after comparison would credit the policy for that. So Optid also runs
control trials, which measure the same way but change nothing. The first
`min_controls` trials of each policy are controls, then a random
`control_fraction` of them. A change counts as an improvement only if stalls fell
by `improvement_percent` points more than in the controls. Every dry-run
trial is a control, and a dry run tries every policy, enabled or not, so running
dry first also collects this data.

### Learning

Trials are kept in `trials.json` (the latest 200). A policy is suspended when three
of its last five conclusive trials regressed, or when none of five improved. To
start over, stop the daemon and delete that file.

## Policies

All are experimental and off by default.

| Policy | Acts on | Change | Eligible only when |
|---|---|---|---|
| `swappiness` | memory PSI | raise `vm.swappiness` to `target` | all swap is zram, file refaults dominate, CPU is not contended |
| `page_cluster` | memory PSI | `vm.page-cluster` to 0 | all swap is zram and pages are being swapped in |
| `governor` | CPU PSI | cpufreq governor to `target` | there is thermal headroom |
| `nice` | CPU PSI | lower CPU priority | process matches `processes` |
| `io_priority` | I/O PSI | lower best-effort I/O priority | process matches `processes`, and the busiest disk uses `bfq` or `mq-deadline` |
| `cgroup_memory` | memory PSI | set `memory.high` | cgroup is listed in `groups` and exceeds its limit |

Optid also reports findings that never cause a change: contention, thrashing, swap
activity, inefficient or direct reclaim, poor zram compression, a memory
forecast, thermal limits, slow disks, background writeback and the heaviest
process. They appear in `optid status`.

## Command line

```
optid run                 run the daemon in the foreground
optid status [--json]     show the running daemon's state
optid monitor             live metrics; --interval N, --count N
optid benchmark           measure for --duration seconds, or around "-- command"
optid benchmark --trials  export recorded trials
optid config check        validate the configuration
optid rollback            restore everything Optid changed
optid --dry-run           run without changing anything
optid --version, --help
```

`--config FILE` works with `run` and `config check`. The status socket belongs to
the daemon's user alone, so use root to query a system daemon. After `rollback`, a
running daemon makes no more changes until it is restarted.

## Configuration

Optid reads `/etc/optid/config.json`, or built-in defaults if it does not exist.
Unknown keys and out-of-range values are errors. As root, Optid refuses a file that
is group- or world-writable. Omitted keys keep their defaults; [config.json](config.json)
shows almost all of them. Durations are in seconds and thresholds are PSI percentages.

To opt in to a policy, enable it and turn dry-run off:

```json
{
    "dry_run": false,
    "policies": {
        "swappiness": { "enabled": true },
        "nice": { "enabled": true, "processes": ["updatedb", "baloo_file*"] },
        "cgroup_memory": { "enabled": true, "groups": [{ "path": "batch", "high_mib": 2048 }] }
    }
}
```

- `log_level`: `debug`, `info` or `warn`. `debug` adds findings.
- `policies.*.workloads`: limits a policy to these workloads. Empty means any.
- `exclude`: process-name globs that no policy touches and no profile matches.
- `workloads`: adds profiles; using a built-in's name replaces it.

Names match the kernel's process name, which is cut to 15 characters.

```json
{ "workloads": [{ "name": "rendering", "processes": ["blender"],
                  "min_process_cpu": 200, "min_system_cpu": 50, "interval": 5 }] }
```

Built-in classes are `idle`, `normal`, `cpu-intensive`, `memory-intensive`,
`io-intensive`, `mixed`, `gaming` and `compilation`. A process name alone never selects a
built-in profile; system-wide activity must agree. A new class takes effect after it
has won for `workload_dwell` seconds.

## Installation

On x86_64 Linux, with curl and OpenSSL 3:

```sh
curl -fsSL https://raw.githubusercontent.com/arcbaseproject/optid/main/get.sh | sudo sh
```

This installs Optid and turns on daily updates. It does not start the daemon; see
below for that. Updates run as root, so each release must be signed by the key in
[get.sh](get.sh). An update restarts Optid if it is running, and is refused if the
new version rejects your configuration.

```sh
sudo optid-update                                    # update now
sudo unlink /var/service/optid-update                # stop updates (runit)
sudo systemctl disable --now optid-update.timer      # stop updates (systemd)
sudo optid-uninstall
```

From source, without turning on updates:

```sh
make
sudo ./install.sh         # installs files; never enables or starts a service
sudo ./uninstall.sh       # rolls back, then removes the program
```

**Void Linux (runit).** `install.sh` creates `/etc/sv/optid` with a size-bounded `svlogd`
log in `/var/log/optid`.

```sh
sudo ln -s /etc/sv/optid /var/service/     # enable
sudo sv status optid
sudo rm /var/service/optid                 # disable
```

**systemd.** Where `/etc/sv` does not exist, it installs a sandboxed unit instead:
`sudo systemctl daemon-reload && sudo systemctl enable --now optid`.

## Safety

- [internal/settings](internal/settings/settings.go) is the only package that modifies
  the system, and only for an allowlist of targets. Values are range-checked.
- Originals are written durably to a journal before any change. They are restored on
  exit, and at the next start after a crash. A reboot resets all of these settings, so
  a journal from an earlier boot is discarded.
- Every write is read back. If one change of a batch fails, the batch is undone.
- If something else has changed a setting since, Optid leaves it alone and suspends
  that policy.
- Process policies only lower priority, skip real-time tasks and init, and verify
  process start times so that a reused ID is never touched.
- `memory.high` is never set below 75% of a group's current use.
- A lock prevents two instances. Live mode requires root.

Optid never drops caches, resets zram, disables swap, kills processes, or touches
security mitigations and thermal protection.

State is in `/var/lib/optid` and the lock and socket in `/run/optid`. For other
users these are in `$XDG_STATE_HOME/optid` and `$XDG_RUNTIME_DIR/optid`.

## Benchmarking

Optid's own trials are observational. To establish that a policy helps you, run a
controlled A/B test with a repeatable workload:

```sh
optid benchmark --label off --format csv --output off1.csv -- make -j8
optid benchmark --label on  --format csv --output on1.csv  -- make -j8
```

Alternate the two configurations, start each run from the same cache state, do at
least five of each, and compare the spread as well as the mean. The measure of
success is `elapsed_seconds`; stall percentages help explain it. Lower
resource use alone is not an improvement.

### Results so far

Only `nice` has been benchmarked: a fixed CPU-bound job on a 4-CPU Void Linux VM
(Linux 7.3), competing with four background spinning threads. This is a best case,
with short trial windows and runs alternating between off and on.

| Condition | Seconds |
|---|---|
| no background load | 39.8 (1 run) |
| background load, Optid off | 75.3 to 76.3 (5 runs) |
| background load, Optid on | 47.5 to 47.8 (5 runs) |
| background in a separate session, off | 79.9, 81.9 |
| background in a separate session, on | 75.6, 80.0 |

In separate sessions, scheduler autogrouping cancels the effect. Optid judged
those trials neutral and undid the change each time.

## Overhead

Measured once, in dry run with two policies enabled, on a Ryzen 5 5600G (12 threads,
Linux 7.3) with default intervals:

| Condition | Resident memory | CPU, share of one thread |
|---|---|---|
| 4 minutes, nearly idle desktop | 6.4 MiB | 0.011% |
| after a further 2.5 minutes with 18 busy loops | 9.1 MiB | 0.081% (average of the whole run) |

A sample takes about 75 µs and a full process scan about 2 ms (`make bench`).
`optid status` shows your own figures.

## Architecture

| Path | Role |
|---|---|
| [main.go](main.go), [commands.go](commands.go) | command line |
| [daemon.go](daemon.go), [psi.go](psi.go) | main loop, socket, PSI triggers |
| [internal/config](internal/config/config.go) | defaults and validation |
| [internal/metrics](internal/metrics/metrics.go) | one `Sample` per cycle, process scans |
| [internal/workload](internal/workload/workload.go) | classification |
| [internal/engine](internal/engine/engine.go) | policies, trials, verdicts, findings |
| [internal/settings](internal/settings/settings.go) | allowlist, journal, rollback, lock |

All state belongs to the main loop. Two other goroutines only feed it: one waits for PSI
events, one serves the socket. Tests use fake `/proc` and `/sys` trees and
never modify the host.

## Known limitations

- **Only `nice` has been shown to help**, in one synthetic benchmark. The other defaults
  are reasoned, not tuned.
- `io_priority` and `cgroup_memory` make some processes wait for the sake of others, but are
  judged by system-wide stalls, so Optid may undo them even when they help.
- `cgroup_memory` needs cgroup v2 at `/sys/fs/cgroup`. Void mounts it elsewhere by default;
  set `CGROUP_MODE=unified` in `/etc/rc.conf` and reboot.
- With zswap in front of zram, the zram figures miss pages that zswap holds.
- Policies need PSI (Linux 4.20+ with `CONFIG_PSI`). Without it Optid only monitors.
- Trials cannot observe an application's throughput or latency, only stalls, and the
  verdicts use thresholds rather than statistical tests.
- Other tuners (ananicy-cpp, power-profiles-daemon, TuneD) may manage the same settings.
  Optid yields when it notices, but it is better to leave the policy off.
- With scheduler autogrouping, `nice` has no useful effect between sessions. Children
  started while a process is deprioritised inherit its priority and are not restored.
- Thermal throttle counts exist only on Intel; elsewhere Optid uses temperature alone.
- Gaming detection uses process names and system activity, not GPU load.
- Disk figures skip device-mapper and MD devices and use their backing disks.

## Future work

- Paired statistical tests over accumulated trials.
- Application-supplied performance signals, such as frame times.
- Per-cgroup PSI, to see who is stalling.

## License

[MIT](LICENSE)
