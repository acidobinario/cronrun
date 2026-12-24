<h1 align="center">cronrun</h1>

<p align="center"><strong>cron for Chile — Santiago time, skips feriados, ±jitter, on/off without restarts.</strong></p>

<p align="center">
  <a href="LICENSE"><img alt="License: MITNC-1.1" src="https://img.shields.io/badge/License-MITNC--1.1-red.svg"></a>
  <img alt="Python 3.9+" src="https://img.shields.io/badge/python-3.9%2B-blue.svg">
  <img alt="Dependencies: none" src="https://img.shields.io/badge/dependencies-none-success.svg">
  <img alt="Platform: linux" src="https://img.shields.io/badge/platform-linux-lightgrey.svg">
  <img alt="Timezone: America/Santiago" src="https://img.shields.io/badge/tz-America%2FSantiago-informational.svg">
</p>

A tiny cron-like job runner: times in **America/Santiago** (DST handled),
**skips feriados**, adds **random jitter** per run, and lets you turn
individual jobs **on/off** without restarting anything.

```bash
cronrun add morning --at 09:00 -- /path/to/job.sh arg
cronrun add evening --at 18:00 -- /path/to/other.sh
cronrun off morning        # suspend one job, takes effect within ~30s
cronrun on morning
cronrun next               # when each job will actually run
```

What that looks like:

```
$ cronrun list
morning         on   09:00 ±120s mon-fri nofer   report.sh --daily   last: 2026-12-28
evening         on   18:00 ±120s mon-fri nofer   closeout.sh         last: 2026-12-28

$ cronrun next
morning         2026-12-29T09:01:37-03:00
evening         2026-12-29T17:58:44-03:00
```

No dependencies. One Python file. State in `~/.cronrun/`.

## Requirements

- Python **3.9+** (stdlib only, incl. `zoneinfo`)
- Internet once every ~30 days to refresh the feriado list (cached in
  `~/.cronrun/holidays.json`; with no cache and no network, feriados are
  unknown and jobs may run on them — you'll see a warning)

## Install

```bash
git clone https://github.com/acidobinario/cronrun ~/dev/cronrun
mkdir -p ~/.local/bin
ln -s ~/dev/cronrun/cronrun ~/.local/bin/cronrun   # if ~/.local/bin is in PATH
```

Then keep the daemon running. Any of:

```bash
nohup cronrun run >> ~/.cronrun/daemon.log 2>&1 &
```

or a systemd **user** service at `~/.config/systemd/user/cronrun.service`:

```ini
[Unit]
Description=cronrun scheduler (Chile time, feriados aware)

[Service]
ExecStart=%h/.local/bin/cronrun run
Restart=on-failure

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload
systemctl --user enable --now cronrun
loginctl enable-linger "$USER"   # keep it running when you log out
```

## Commands

| command | what it does |
|---|---|
| `cronrun add NAME --at 09:00 [options] -- CMD ARGS...` | add a job |
| `cronrun list` | list jobs, schedules and last run |
| `cronrun next` | exact next run time of each job (jitter included) |
| `cronrun on NAME` / `cronrun off NAME` | enable / suspend a job |
| `cronrun rm NAME` | remove a job |
| `cronrun holidays [YEAR]` | show known Chilean feriados |
| `cronrun run [--once]` | daemon loop (`--once`: single check, for testing) |

### `add` options

| option | default | meaning |
|---|---|---|
| `--at` | (required) | `HH:MM` 24h, **Chile time** |
| `--jitter` | `120` | random ± seconds per run (120 = ±2 min) |
| `--days` | `mon-fri` | `mon-fri`, `mon,wed,fri`, `all`, ... |
| `--no-skip-holidays` | off | run even on feriados |

The command goes after `--` (options first):

```bash
cronrun add backup --at 23:30 --jitter 600 --days all -- /home/me/bin/backup.sh
```

## Configuring what a job runs

Two ways:

1. `cronrun rm NAME` and `cronrun add ...` again with the new command.
2. Edit `~/.cronrun/jobs.json` directly — the daemon re-reads it every ~30
   seconds, so changes (including manual edits) apply without a restart:

```json
{
  "jobs": [
    {
      "name": "morning",
      "at": "09:00",
      "jitter": 120,
      "days": "mon-fri",
      "skip_holidays": true,
      "enabled": true,
      "command": ["/home/me/bin/report.sh", "--daily"]
    }
  ]
}
```

## How scheduling works

- Everything is computed in `America/Santiago`; DST transitions are handled by
  `zoneinfo`, no config needed.
- Each day, every job gets a **fixed random offset** of ±`--jitter` seconds
  (seeded by job name + date, so it never changes for that day and survives
  restarts — no double-draw, no drift).
- A job runs when the daemon's clock (checked every ~30s) passes that exact
  moment. If the daemon was down, a missed job still fires if it is less than
  **15 minutes** late; later than that it is skipped until the next day.
- Each job runs at most once per day (recorded in `~/.cronrun/state.json`).
- Feriados come from the free [nager.date](https://date.nager.at) API
  (`/PublicHolidays/{year}/CL`), cached per year and refreshed every 30 days —
  Chile does move/add feriados during the year.
- Jobs run detached: output goes to `~/.cronrun/logs/<name>.log`; the daemon
  never waits for them.

## Files

```
~/.cronrun/
  jobs.json       job definitions (yours to edit)
  state.json      last-run day per job (managed by the daemon)
  holidays.json   feriado cache per year
  logs/<name>.log per-job output
```

## Tests

```bash
python3 tests/test_cronrun.py
```

Plain asserts, no framework: day/time parsing, jitter bounds and determinism,
tick decisions (feriado, weekend, double-run, grace window), holiday caching
and offline fallback, and the add/on/off/rm CLI flow.

## Limitations

- Run **one** daemon only: there is no lock file, two instances could
  double-fire a job.
- No catch-up beyond the 15-minute grace window (by design: a 9am report
  shouldn't go out at 11pm after a reboot).
- Commands are not run in a shell: no pipes, `&&` or env expansion. Wrap those
  in a script.

## License

[MITNC-1.1](https://github.com/the-shop/mitnc) — MIT-style permissive terms
for everyone except Excluded Parties (see [LICENSE](LICENSE)). Source-available,
not OSI open source.
