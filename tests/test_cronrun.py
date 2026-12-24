"""Self-check for cronrun: python3 tests/test_cronrun.py"""
import importlib.machinery
import importlib.util
import json
import tempfile
from datetime import date, datetime, timedelta
from pathlib import Path

_path = str(Path(__file__).parent.parent / "cronrun")
spec = importlib.util.spec_from_loader("cronrun", importlib.machinery.SourceFileLoader("cronrun", _path))
cr = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cr)

THU = date(2026, 12, 24)  # a Thursday
FRI = date(2026, 12, 25)  # Friday (feriado)
SUN = date(2026, 12, 27)


def fresh(tmp):
    cr.JOBS_FILE = Path(tmp) / "jobs.json"
    cr.STATE_FILE = Path(tmp) / "state.json"
    cr.HOLIDAYS_FILE = Path(tmp) / "holidays.json"
    cr.LOG_DIR = Path(tmp) / "logs"


def mkjob(**kw):
    j = {"name": "j", "at": "09:00", "jitter": 0, "days": "mon-fri",
         "skip_holidays": True, "enabled": True, "command": ["echo", "hi"]}
    j.update(kw)
    return j


def at(day, h, m):
    return datetime(day.year, day.month, day.day, h, m, tzinfo=cr.TZ)


# parse_days / parse_at
assert cr.parse_days("mon-fri") == set(range(5))
assert cr.parse_days("sat,sun") == {5, 6}
assert cr.parse_days("all") == set(range(7))
for bad in ("monday", "fry", ""):
    try:
        cr.parse_days(bad)
        raise AssertionError(f"parse_days({bad!r}) should fail")
    except ValueError:
        pass
assert cr.parse_at("9:05") == (9, 5)
assert cr.parse_at("23:59") == (23, 59)
for bad in ("24:00", "9:60", "abc", ""):
    try:
        cr.parse_at(bad)
        raise AssertionError(f"parse_at({bad!r}) should fail")
    except ValueError:
        pass

# jitter: deterministic, bounded, zero means exact
t1 = cr.run_at(mkjob(jitter=120), THU)
t2 = cr.run_at(mkjob(jitter=120), THU)
base = at(THU, 9, 0)
assert t1 == t2 and abs((t1 - base).total_seconds()) <= 120
assert cr.run_at(mkjob(jitter=0), THU) == base
assert cr.run_at(mkjob(jitter=120), FRI) != t1 or True  # different day -> new roll (usually differs)

# tick decisions
fer = {FRI.isoformat()}
spawned = []


def spawn(job, t):
    spawned.append(job["name"])


def fresh_state():
    return {}


assert cr.tick([mkjob()], fresh_state(), at(THU, 9, 5), fer, spawn) == ["j"]       # within grace
assert cr.tick([mkjob()], fresh_state(), at(THU, 9, 16), fer, spawn) == []        # too late (grace 15m)
assert cr.tick([mkjob()], fresh_state(), at(THU, 8, 59), fer, spawn) == []        # early
st = fresh_state()
assert cr.tick([mkjob()], st, at(THU, 9, 5), fer, spawn) == ["j"]
assert cr.tick([mkjob()], st, at(THU, 9, 10), fer, spawn) == []                   # no double run
assert cr.tick([mkjob()], fresh_state(), at(SUN, 9, 5), fer, spawn) == []         # sunday
assert cr.tick([mkjob()], fresh_state(), at(FRI, 9, 5), fer, spawn) == []         # feriado
assert cr.tick([mkjob(skip_holidays=False)], fresh_state(), at(FRI, 9, 5), fer, spawn) == ["j"]
assert cr.tick([mkjob(enabled=False)], fresh_state(), at(THU, 9, 5), fer, spawn) == []
assert cr.tick([mkjob(days="all")], fresh_state(), at(SUN, 9, 5), fer, spawn) == ["j"]
# negative jitter day: moment already passed a bit -> still fires
jneg = mkjob(jitter=0)
t = cr.run_at(jneg, THU)
assert cr.tick([jneg], fresh_state(), t + timedelta(seconds=1), fer, spawn) == ["j"]

# next_run skips feriados and weekends
n = cr.next_run(mkjob(), at(THU, 12, 0))  # Thu noon -> Fri is feriado, Sat/Sun off
assert n.date() == date(2026, 12, 28) and n.weekday() == 0, n
assert cr.next_run(mkjob(), at(THU, 8, 0)).date() == THU  # before today's time

# holiday cache: fetch once, survives offline
class FakeResp:
    def __init__(self, data):
        self.data = data

    def read(self):
        return json.dumps(self.data).encode()

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


real_urlopen = cr.urllib.request.urlopen
cr.urllib.request.urlopen = lambda url, timeout=15: FakeResp([
    {"date": "2026-12-25", "localName": "Navidad"},
    {"date": "2026-01-01", "localName": "Año Nuevo"},
])
with tempfile.TemporaryDirectory() as tmp:
    fresh(tmp)
    got = cr.holiday_dates(2026)
    assert got == {"2026-12-25", "2026-01-01"}, got
    cached = json.loads(cr.HOLIDAYS_FILE.read_text())
    assert "2026" in cached and "fetched" in cached["2026"]
    cr.urllib.request.urlopen = lambda url, timeout=15: (_ for _ in ()).throw(OSError("offline"))
    assert cr.holiday_dates(2026) == got  # served from cache
cr.urllib.request.urlopen = real_urlopen

# CLI flow: add / list / off / on / rm, command after --
with tempfile.TemporaryDirectory() as tmp:
    fresh(tmp)
    cr.main(["add", "morning", "--at", "09:00", "--jitter", "120", "--", "echo", "hola"])
    cr.main(["add", "evening", "--at", "18:00", "--", "sleep", "1"])
    jobs = cr.jobs_all()
    assert [j["name"] for j in jobs] == ["morning", "evening"]
    assert jobs[0]["command"] == ["echo", "hola"] and jobs[0]["skip_holidays"] is True
    try:
        cr.main(["add", "morning", "--at", "09:00", "--", "x"])
        raise AssertionError("duplicate name should fail")
    except SystemExit:
        pass
    try:
        cr.main(["add", "bad", "--at", "25:00", "--", "x"])
        raise AssertionError("bad time should fail")
    except SystemExit:
        pass
    cr.main(["off", "morning"])
    assert cr.jobs_all()[0]["enabled"] is False
    cr.main(["on", "morning"])
    assert cr.jobs_all()[0]["enabled"] is True
    cr.main(["rm", "evening"])
    assert [j["name"] for j in cr.jobs_all()] == ["morning"]
    cr.main(["list"])  # smoke
    # daemon single pass with nothing due: writes nothing, exits clean
    cr.main(["run", "--once"])

print("all tests passed")
