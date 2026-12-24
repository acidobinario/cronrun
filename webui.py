#!/usr/bin/env python3
"""cronrun web service: calendar + job editor over the same JSON state.

  python3 webui.py [--host 127.0.0.1] [--port 8080]

Serves webui.html and a JSON API, and runs the scheduler in a background
thread (same core as `cronrun run`). No dependencies. Protect the port: the
API can add jobs that run arbitrary commands.
"""
import argparse
import importlib.machinery
import importlib.util
import json
import shlex
import threading
import time
from datetime import date, datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlparse

HERE = Path(__file__).parent
_spec = importlib.util.spec_from_loader(
    "cronrun", importlib.machinery.SourceFileLoader("cronrun", str(HERE / "cronrun")))
cr = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(cr)

LOCK = threading.Lock()  # serializes file mutations from API calls
HTML = (HERE / "webui.html").read_text(encoding="utf-8")


def api_error(code, msg):
    return code, {"error": msg}


def save_jobs(jobs):
    cr.save(cr.JOBS_FILE, {"jobs": jobs})


def job_public(j, now, nexts, state):
    return {
        "name": j["name"], "at": j["at"], "jitter": j.get("jitter", 120),
        "days": j.get("days", "mon-fri"), "skip_holidays": j.get("skip_holidays", True),
        "enabled": j.get("enabled", True), "command": " ".join(j["command"]),
        "next": nexts.get(j["name"]), "last": state.get(j["name"]),
    }


def get_overview():
    cr.load_config()
    now = datetime.now(cr.TZ)
    jobs = cr.jobs_all()
    state = cr.load(cr.STATE_FILE, {})
    nexts = {}
    for j in jobs:
        t = cr.next_run(j, now)
        nexts[j["name"]] = t.isoformat() if t else None
    runs = cr.load(cr.RUNS_FILE, [])[-50:][::-1]
    return 200, {
        "country": cr.COUNTRY, "tz": cr.TZ.key, "now": now.isoformat(),
        "jobs": [job_public(j, now, nexts, state) for j in jobs],
        "skips": sorted(cr.load_skips()), "runs": runs,
    }


def get_calendar(year, month):
    cr.load_config()
    cr.holiday_dates(year)  # ensure cache for the month's year
    names = cr.holiday_names(year)
    skips = cr.load_skips()
    ran = {}
    for r in cr.load(cr.RUNS_FILE, []):
        ran.setdefault(r["ts"][:10], []).append(r["job"])
    day = date(year, month, 1)
    days = []
    while day.month == month:
        iso = day.isoformat()
        days.append({
            "date": iso, "weekday": day.isoweekday() - 1, "holiday": names.get(iso),
            "skip": iso in skips, "runs": sorted(set(ran.get(iso, []))),
        })
        day += timedelta(days=1)
    return 200, {"year": year, "month": month, "days": days,
                 "first_weekday": date(year, month, 1).isoweekday() - 1}


def post_job(body):
    try:
        name = body["name"].strip()
        at = body.get("at", "09:00")
        days = body.get("days", "mon-fri")
        jitter = int(body.get("jitter", 120))
        command = shlex.split(body.get("command", ""))
        cr.parse_at(at)
        cr.parse_days(days)
    except (KeyError, AttributeError, TypeError, ValueError) as e:
        return api_error(400, f"bad job: {e}")
    if not command:
        return api_error(400, "empty command")
    with LOCK:
        jobs = cr.jobs_all()
        if any(j["name"] == name for j in jobs):
            return api_error(409, f"job {name!r} exists")
        jobs.append({"name": name, "at": at, "jitter": jitter, "days": days,
                     "skip_holidays": bool(body.get("skip_holidays", True)),
                     "enabled": bool(body.get("enabled", True)), "command": command})
        save_jobs(jobs)
    return 201, {"ok": True}


def patch_job(name, body):
    with LOCK:
        jobs = cr.jobs_all()
        job = next((j for j in jobs if j["name"] == name), None)
        if not job:
            return api_error(404, f"no job {name!r}")
        try:
            if "at" in body:
                cr.parse_at(body["at"])
                job["at"] = body["at"]
            if "days" in body:
                cr.parse_days(body["days"])
                job["days"] = body["days"]
            if "jitter" in body:
                job["jitter"] = int(body["jitter"])
            if "command" in body:
                command = shlex.split(body["command"])
                if not command:
                    return api_error(400, "empty command")
                job["command"] = command
            if "skip_holidays" in body:
                job["skip_holidays"] = bool(body["skip_holidays"])
            if "enabled" in body:
                job["enabled"] = bool(body["enabled"])
        except (TypeError, ValueError) as e:
            return api_error(400, f"bad field: {e}")
        save_jobs(jobs)
    return 200, {"ok": True}


def delete_job(name):
    with LOCK:
        jobs = cr.jobs_all()
        rest = [j for j in jobs if j["name"] != name]
        if len(rest) == len(jobs):
            return api_error(404, f"no job {name!r}")
        save_jobs(rest)
    return 200, {"ok": True}


def post_skip(dstr):
    try:
        d = date.fromisoformat(dstr)
    except (TypeError, ValueError):
        return api_error(400, f"bad date {dstr!r}")
    with LOCK:
        skips = sorted(set(cr.load(cr.SKIP_FILE, [])) | {d.isoformat()})
        cr.save(cr.SKIP_FILE, skips)
    return 200, {"skips": skips}


def delete_skip(dstr):
    with LOCK:
        skips = [s for s in cr.load(cr.SKIP_FILE, []) if s != dstr]
        cr.save(cr.SKIP_FILE, skips)
    return 200, {"skips": skips}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        print(f"cronrun: web {self.address_string()} {fmt % args}")

    def _send(self, code, obj, ctype="application/json"):
        body = obj if isinstance(obj, bytes) else json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype + "; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return json.loads(self.rfile.read(n) or b"{}")

    def do_GET(self):
        url = urlparse(self.path)
        if url.path == "/":
            return self._send(200, HTML.encode(), "text/html")
        qs = parse_qs(url.query)
        if url.path == "/api/overview":
            return self._send(*get_overview())
        if url.path == "/api/calendar":
            try:
                year = int(qs.get("year", [datetime.now(cr.TZ).year])[0])
                month = int(qs.get("month", [datetime.now(cr.TZ).month])[0])
                if not (1 <= month <= 12):
                    raise ValueError
            except ValueError:
                return self._send(*api_error(400, "bad year/month"))
            return self._send(*get_calendar(year, month))
        return self._send(*api_error(404, "not found"))

    def do_POST(self):
        url = urlparse(self.path)
        try:
            body = self._body()
        except ValueError:
            return self._send(*api_error(400, "bad json"))
        if url.path == "/api/jobs":
            return self._send(*post_job(body))
        if url.path == "/api/skip":
            return self._send(*post_skip(body.get("date")))
        return self._send(*api_error(404, "not found"))

    def do_PATCH(self):
        name = urlparse(self.path).path.removeprefix("/api/jobs/").removesuffix("/")
        try:
            body = self._body()
        except ValueError:
            return self._send(*api_error(400, "bad json"))
        return self._send(*patch_job(name, body))

    def do_DELETE(self):
        path = urlparse(self.path).path
        if path.startswith("/api/skip/"):
            return self._send(*delete_skip(path.removeprefix("/api/skip/")))
        name = path.removeprefix("/api/jobs/").removesuffix("/")
        return self._send(*delete_job(name))


def main():
    p = argparse.ArgumentParser(description="cronrun web service")
    p.add_argument("--host", default="127.0.0.1")
    p.add_argument("--port", type=int, default=8080)
    p.add_argument("--no-schedule", action="store_true",
                   help="serve the UI only; another daemon (cronrun run / systemd) fires the jobs")
    args = p.parse_args()
    cr.load_config()
    print(f"cronrun: web ui on http://{args.host}:{args.port} (tz {cr.TZ.key}, country {cr.COUNTRY})"
          + (" — not scheduling" if args.no_schedule else ""))

    def loop():
        while True:
            try:
                cr.scheduler_tick()
            except Exception as e:  # keep the scheduler alive no matter what
                print(f"cronrun: scheduler error: {e}")
            time.sleep(30)

    if not args.no_schedule:
        threading.Thread(target=loop, daemon=True).start()
    ThreadingHTTPServer((args.host, args.port), Handler).serve_forever()


if __name__ == "__main__":
    main()
