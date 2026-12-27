<h1 align="center">cronrun</h1>

<p align="center"><strong>cron that knows your country — local timezone, skips public holidays, ±jitter, retries, docker jobs, web UI.</strong></p>

<p align="center">
  <a href="LICENSE"><img alt="License: MITNC-1.1" src="https://img.shields.io/badge/License-MITNC--1.1-red.svg"></a>
  <img alt="Go 1.23+" src="https://img.shields.io/badge/go-1.23%2B-00ADD8.svg">
  <img alt="Dependencies: none" src="https://img.shields.io/badge/dependencies-none-success.svg">
  <img alt="Platform: linux" src="https://img.shields.io/badge/platform-linux-lightgrey.svg">
  <a href="https://date.nager.at"><img alt="Holiday data: nager.date" src="https://img.shields.io/badge/holidays-%7E110%20countries-blueviolet.svg"></a>
  <a href="https://github.com/acidobinario/cronrun/actions/workflows/ci.yml"><img alt="ci" src="https://github.com/acidobinario/cronrun/actions/workflows/ci.yml/badge.svg"></a>
</p>

<p align="center">
  <a href="docs/screenshot.png">
    <img src="docs/screenshot.png" alt="Cronrun dashboard with three sample jobs, completed and projected runs, Chilean holidays and a pause on December 31" width="100%">
  </a>
</p>

Cronrun schedules commands in your **local timezone**, handles daylight
saving changes and can skip **public holidays** in the roughly 110 countries
covered by [Nager.Date](https://date.nager.at). Add random jitter, retry
failed commands and track exit codes from the CLI or the
[web dashboard](#web-ui).

The scheduler and responsive dashboard ship in one Go binary. The server
uses the Go standard library, and the UI uses plain HTML, CSS and JavaScript.
No frontend build step is required.

```
$ cronrun list
morning          on   09:00 ±120s mon-fri nohol      report.sh --daily        last: 2026-12-28
evening          on   18:00 ±120s mon-fri nohol      closeout.sh              [retries=2] last: 2026-12-28

$ cronrun next
morning          2026-12-29T09:01:37-03:00
evening          2026-12-29T17:58:44-03:00
```

## Requirements

- Go **1.23+** to build (or use Docker, see below)
- Internet once every ~30 days to refresh your country's holiday list (cached;
  offline with no cache → holidays unknown, jobs run every day, warning shown)

## Install

```bash
git clone https://github.com/acidobinario/cronrun ~/dev/cronrun
cd ~/dev/cronrun && go build .
mkdir -p ~/.local/bin && ln -s ~/dev/cronrun/cronrun ~/.local/bin/cronrun
```

Keep the daemon running (`cronrun run`) via nohup, tmux, or a systemd user
service at `~/.config/systemd/user/cronrun.service`:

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
systemctl --user daemon-reload && systemctl --user enable --now cronrun
loginctl enable-linger "$USER"
```

## Commands

| command | what it does |
|---|---|
| `cronrun add NAME --at 09:00 [options] -- CMD ARGS...` | add a job (name first, options after) |
| `cronrun list` / `cronrun next` | jobs + schedules / exact next run times |
| `cronrun on NAME` / `off NAME` | enable / suspend a job |
| `cronrun skip DATE` / `unskip DATE` | pause / resume all jobs on a day |
| `cronrun rm NAME` | remove a job |
| `cronrun runnow NAME` | trigger a job now (recorded as a manual run, blocks until done) |
| `cronrun kill NAME` | terminate a running job |
| `cronrun logs NAME [-n N]` | tail the latest run's log |
| `cronrun holidays [YEAR]` | known public holidays for your country |
| `cronrun config [--country CC] [--tz ZONE] [--webhook URL\|none]` | show / set country, timezone, failure webhook |
| `cronrun run [--once]` | scheduler daemon |
| `cronrun serve [--host H] [--port P] [--no-schedule]` | web UI (+ scheduler unless `--no-schedule`) |

### `add` options

| option | default | meaning |
|---|---|---|
| `--at` | (required) | `HH:MM` 24h, local time |
| `--jitter` | `120` | random ± seconds per run, fixed per day |
| `--days` | `mon-fri` | `mon-fri`, `mon,wed,fri`, `all`, ... |
| `--timeout` | `3600` | kill the job (whole process group) after N seconds |
| `--retries` | `0` | retry failed runs with exponential backoff (2m→30m cap) |
| `--env K=V` | — | environment variables (repeatable) |
| `--cwd DIR` | home | working directory |
| `--webhook URL` | global | per-job failure webhook (`none` disables) |
| `--catch-up` | off | run once on daemon start if today's slot was missed |
| `--no-skip-holidays` | off | run on holidays too |
| `--docker-image IMG` | — | run the job in a docker container instead of the host |
| `--docker-volume HOST:CT` | — | container mounts (repeatable) |
| `--docker-net` / `--docker-workdir` / `--docker-env K=V` | — | docker run options |

## Configuration

First run detects your **timezone** (system) and **country** (locale, or one
geolocation call to ip-api.com), saved to `~/.cronrun/config.json`. Detection
is best effort — check and override:

```bash
cronrun config                                        # show country, tz, webhook
cronrun config --country CL --tz America/Santiago     # override
cronrun config --webhook https://hooks.example/x      # global failure webhook
```

Environment overrides (handy in containers): `CRONRUN_DIR`, `CRONRUN_COUNTRY`,
`CRONRUN_TZ`, `CRONRUN_TOKEN`. The daemon re-reads config and jobs every ~30s —
changes apply without restarts.

## Jobs as data

Edit `~/.cronrun/jobs.json` directly if you prefer; the daemon picks it up:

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
      "timeout": 3600,
      "retries": 2,
      "env": {"TZ": "America/Santiago"},
      "command": ["/home/me/bin/report.sh", "--daily"],
      "webhook": null,
      "catch_up": false
    },
    {
      "name": "nightly-build",
      "at": "23:30",
      "docker": {
        "image": "golang:1.25",
        "volumes": ["/home/me/proj:/src"],
        "workdir": "/src",
        "env": {"GOFLAGS": "-mod=readonly"}
      },
      "command": ["go", "test", "./..."]
    }
  ]
}
```

## Secrets

`~/.cronrun/secrets.json` (mode 0600) holds values referenced in commands and
env as `${SECRET.NAME}`:

```bash
cronrun serve            # then use the Secrets panel, or edit the file
```

Referencing a secret that doesn't exist fails the job with a clear error; the
web UI never returns secret values, only names.

## How scheduling works

- One **daemon, enforced**: `flock` on `~/.cronrun/daemon.lock` — a second
  daemon refuses to start, so jobs can't double-fire.
- Each day every job gets a **fixed random offset** of ±`--jitter` seconds,
  seeded by job name + date (stable across restarts).
- A missed job fires if it is less than **15 minutes** late; `catch_up: true`
  jobs instead run once at daemon start.
- Runs are tracked end-to-end in `runs.json`: `running → ok | fail | timeout`,
  with exit code, duration, trigger and attempt number. Failed runs retry
  (`--retries`) with exponential backoff; final failures hit the webhook.
- Logs live in `~/.cronrun/logs/<job>/<timestamp>.log` (last 100 kept per job).
- Holidays come from the free [nager.date](https://date.nager.at) API, cached
  per country+year, refreshed every 30 days.
- SIGTERM stops the daemon gracefully (children get SIGTERM too).

## Web UI

```bash
cronrun serve                   # http://127.0.0.1:8080 — UI + scheduler
cronrun serve --no-schedule     # UI only; `cronrun run` keeps firing the jobs
```

Open [the dashboard](http://127.0.0.1:8080) after starting the server.
On desktop the calendar sits beside the job list. On phones it appears below
the active view.

- **Jobs** — Select **New job** or **Edit** to set the job name, command and schedule.
  Expand the advanced settings for jitter, retries, timeouts, environment
  variables, webhooks, Docker and calendar markers.
- **Runs** — Review recent results across jobs. For command output, select
  **Logs** on the individual job.
- **Secrets** — Save a value and reference it in a command as `${SECRET.NAME}`.
  Saving the same name again replaces its value.
- **Calendar** — Select a date and choose **Pause** beside a projected job
  to skip just that occurrence. Select the same date and choose **Resume**
  to undo it. You can also pause the entire day. Resuming the day preserves
  individual pauses. Pausing does not stop a job already in progress.

The dashboard refreshes every 30 seconds and preserves unsaved edits.
**Run now** and **Stop** require the built-in scheduler. With
`--no-schedule`, use an external scheduler to invoke `cronrun run`.

Set `CRONRUN_TOKEN` to require a bearer token. The dashboard prompts for it
and stores it in the browser.

### Editing a job

This example schedules `daily-backup` for 06:00 on weekdays in Santiago,
skips public holidays and allows two retries. With 120 seconds of jitter,
the start time can vary from 05:58 to 06:02.

To rename a job, change **Job name** and select **Save changes**. Past runs
and logs keep the original name.

<p align="center">
  <a href="docs/edit-job.png">
    <img src="docs/edit-job.png" alt="Edit daily-backup with the job name, command, weekday schedule and expanded timing and retry settings" width="560">
  </a>
</p>

## Docker

```bash
printf 'CRONRUN_COUNTRY=CL\nCRONRUN_TZ=America/Santiago\nCRONRUN_PORT=8080\nCRONRUN_TOKEN=change-me\n' > .env
docker compose up -d --build    # distroless image, ~10 MB, UI on 127.0.0.1:$CRONRUN_PORT
```

The container schedules its own jobs in a `/data` volume — job commands must
exist inside the container. To run **docker jobs** (each job in its own
container), uncomment the `docker.sock` mount in `compose.yaml`.

## Tests

```bash
go test ./...
```

Stdlib tests only: parsing, jitter determinism, tick decisions (holiday, skip
day, weekend, double-run, grace window), retries + webhook, timeout kill,
holiday cache (offline + country scoping), secrets handling and permissions,
and the HTTP API including auth.

## Limitations

- Linux only (uses `flock` and process groups).
- Holiday coverage depends on nager.date (~110 countries).
- No catch-up beyond the grace window unless `catch_up` is set (by design: a
  9am report shouldn't go out at 11pm after a reboot).
- Commands run without a shell: no pipes, `&&` or `$VARS` — wrap those in a
  script. Secret substitution (`${SECRET.NAME}`) is the only expansion.
- The web UI can create jobs that run arbitrary commands; keep it on
  localhost (compose binds `127.0.0.1`) and set `CRONRUN_TOKEN` if anything
  else can reach it.

## License

[MITNC-1.1](https://github.com/the-shop/mitnc) — MIT-style permissive terms
for everyone except Excluded Parties (see [LICENSE](LICENSE)). Source-available,
not OSI open source.
