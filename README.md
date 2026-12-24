<h1 align="center">cronrun</h1>

<p align="center"><strong>cron that knows your country — local timezone, skips public holidays, ±jitter, on/off without restarts.</strong></p>

<p align="center">
  <a href="LICENSE"><img alt="License: MITNC-1.1" src="https://img.shields.io/badge/License-MITNC--1.1-red.svg"></a>
  <img alt="Python 3.9+" src="https://img.shields.io/badge/python-3.9%2B-blue.svg">
  <img alt="Dependencies: none" src="https://img.shields.io/badge/dependencies-none-success.svg">
  <img alt="Platform: linux" src="https://img.shields.io/badge/platform-linux-lightgrey.svg">
  <a href="https://date.nager.at"><img alt="Holiday data: nager.date" src="https://img.shields.io/badge/holidays-%7E110%20countries-blueviolet.svg"></a>
</p>

A tiny cron-like job runner: times in **your local timezone** (DST handled),
**skips public holidays for your country**, adds **random jitter** per run, and
lets you turn individual jobs **on/off** without restarting anything. Born in
Chile (feriados, `America/Santiago`); works in any of the ~110 countries
[nager.date](https://date.nager.at) covers.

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
morning         on   09:00 ±120s mon-fri nohol   report.sh --daily   last: 2026-12-28
evening         on   18:00 ±120s mon-fri nohol   closeout.sh         last: 2026-12-28

$ cronrun next
morning         2026-12-29T09:01:37-03:00
evening         2026-12-29T17:58:44-03:00
```

No dependencies. One Python file. State in `~/.cronrun/`.

## Requirements

- Python **3.9+** (stdlib only, incl. `zoneinfo`)
- Internet once every ~30 days to refresh your country's holiday list (cached
  in `~/.cronrun/holidays.json`; with no cache and no network, holidays are
  unknown and jobs may run on them — you'll see a warning)

## Configuration

On first use, cronrun detects your **timezone** from the system and your
**country** from your locale (or one geolocation call to ip-api.com when the
locale doesn't say), then saves both to `~/.cronrun/config.json`. Detection is
best effort — e.g. an `en_US` locale on a machine in Chile — so check it once
and override if needed:

```bash
cronrun config                                        # show country and tz
cronrun config --country CL --tz America/Santiago     # override
```

The daemon re-reads `config.json` every ~30 seconds, so changes apply without
a restart. Holiday data covers ~110 countries via
[nager.date](https://date.nager.at); if yours isn't covered, holidays are
unknown (warning shown) and jobs run every scheduled day.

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
Description=cronrun scheduler (local timezone, holiday-aware)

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
| `cronrun skip DATE` / `cronrun unskip DATE` | mark / unmark a day no job runs (all jobs) |
| `cronrun rm NAME` | remove a job |
| `cronrun holidays [YEAR]` | show known public holidays for your country |
| `cronrun config [--country CC] [--tz ZONE]` | show or override country and timezone |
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

- Everything is computed in the timezone from `config.json`; DST transitions
  are handled by `zoneinfo`, no config needed.
- Each day, every job gets a **fixed random offset** of ±`--jitter` seconds
  (seeded by job name + date, so it never changes for that day and survives
  restarts — no double-draw, no drift).
- A job runs when the daemon's clock (checked every ~30s) passes that exact
  moment. If the daemon was down, a missed job still fires if it is less than
  **15 minutes** late; later than that it is skipped until the next day.
- Each job runs at most once per day (recorded in `~/.cronrun/state.json`,
  history in `runs.json`).
- `cronrun skip YYYY-MM-DD` (or a calendar click in the web UI) blocks every
  job for that day — vacation, sick day, whatever.
- Public holidays come from the free [nager.date](https://date.nager.at) API
  (`/PublicHolidays/{year}/{country}`), cached per country+year and refreshed
  every 30 days — holiday lists do change during the year.
- Jobs run detached: output goes to `~/.cronrun/logs/<name>.log`; the daemon
  never waits for them.

## Files

```
~/.cronrun/
  config.json     country + timezone (yours to edit)
  jobs.json       job definitions (yours to edit)
  skip.json       manual no-run dates (yours to edit)
  state.json      last-run day per job (managed by the daemon)
  runs.json       recent run history (managed by the daemon)
  holidays.json   holiday cache per country+year
  logs/<name>.log per-job output
```

## Web UI (optional)

`webui.py` serves a small calendar + job editor over the same JSON state:

```bash
python3 webui.py                 # http://127.0.0.1:8080, schedules jobs itself
python3 webui.py --no-schedule   # UI only: cronrun run / systemd keeps firing the jobs
```

The calendar shows public holidays, manually paused days and the days jobs
ran; **click a day to pause/resume all jobs that day** (same as `cronrun skip
YYYY-MM-DD`). Jobs can be added, edited, toggled and deleted from the table,
with next-run shown live.

Or as a Docker service (own job store in a volume, schedules inside the
container — job commands must exist in the container):

```bash
printf 'CRONRUN_COUNTRY=CL\nCRONRUN_TZ=America/Santiago\nCRONRUN_PORT=8080\n' > .env
docker compose up -d --build    # UI on http://127.0.0.1:$CRONRUN_PORT
```

Warning: the UI has no authentication and can create jobs that run arbitrary
commands — keep it on localhost (compose binds `127.0.0.1` by default).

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
- Holiday coverage depends on nager.date (~110 countries); elsewhere holidays
  are unknown and jobs run every scheduled day.
- No catch-up beyond the 15-minute grace window (by design: a 9am report
  shouldn't go out at 11pm after a reboot).
- Commands are not run in a shell: no pipes, `&&` or env expansion. Wrap those
  in a script.

## License

[MITNC-1.1](https://github.com/the-shop/mitnc) — MIT-style permissive terms
for everyone except Excluded Parties (see [LICENSE](LICENSE)). Source-available,
not OSI open source.
