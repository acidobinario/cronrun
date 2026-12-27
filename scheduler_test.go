package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression: the two production bugs — calendar panicking on legacy
// runs.json entries, and null arrays for empty stores.
func TestCalendarLegacyRuns(t *testing.T) {
	testEnv(t)
	if err := os.WriteFile(RunsFile, []byte(`[
		{"job":"old","ts":"2026-12-24T19:27:00-03:00"},
		{"job":"new","start":"2026-12-28T09:00:00-03:00","status":"ok"},
		{"job":"broken","status":"ok"}
	]`), 0o644); err != nil {
		t.Fatal(err)
	}
	out := getCalendar(2026, 12)
	marked := map[string][]string{}
	for _, d := range out["days"].([]map[string]any) {
		for _, r := range d["runs"].([]runMark) {
			marked[d["date"].(string)] = append(marked[d["date"].(string)], r.Job)
		}
	}
	if len(marked["2026-12-24"]) != 1 || len(marked["2026-12-28"]) != 1 {
		t.Fatalf("legacy runs not marked: %v", marked)
	}
}

func TestCalendarProjection(t *testing.T) {
	testEnv(t)
	j1 := mkJob("j1", "09:00", nil) // mon-fri, skips holidays
	off := false
	j2 := mkJob("j2", "09:00", func(j *Job) { j.Enabled = &off })
	j3 := mkJob("j3", "10:00", func(j *Job) { j.SkipHolidays = boolPtr(false) })
	saveJob(t, []Job{j1, j2, j3})
	SaveSkips([]string{"2026-12-28"})
	setNow(t, 2026, 12, 27, 10, 0, 0) // Sunday Dec 27: today
	out := getCalendar(2026, 12)
	proj := map[string][]string{}
	for _, d := range out["days"].([]map[string]any) {
		proj[d["date"].(string)] = d["projected"].([]string)
	}
	for _, past := range []string{"2026-12-24", "2026-12-25", "2026-12-27"} {
		if len(proj[past]) != 0 {
			t.Fatalf("past day %s has projection: %v", past, proj[past])
		}
	}
	if fmt.Sprint(proj["2026-12-29"]) != "[j1 j3]" {
		t.Fatalf("future workday projection: %v", proj["2026-12-29"])
	}
	if fmt.Sprint(proj["2026-12-31"]) != "[j1 j3]" {
		t.Fatalf("future workday projection: %v", proj["2026-12-31"])
	}
	if len(proj["2026-12-28"]) != 0 {
		t.Fatalf("manually skipped day projection: %v", proj["2026-12-28"])
	}
	meta := out["jobs"].([]map[string]any)
	if len(meta) != 3 || meta[0]["color"] == "" || meta[0]["emoji"] == "" {
		t.Fatalf("job meta missing: %v", meta)
	}
	c1, e1 := j1.Visual()
	if c2, e2 := j1.Visual(); c1 != c2 || e1 != e2 {
		t.Fatal("job visuals must be stable")
	}
	j2v := mkJob("j2v", "09:00", func(j *Job) { j.Emoji = "🚀"; j.Color = "#ff6b6b" })
	vc, ve := j2v.Visual()
	if vc != "#ff6b6b" || ve != "🚀" {
		t.Fatalf("override not used: %s %s", vc, ve)
	}
}

func TestOverviewEmptyArrays(t *testing.T) {
	testEnv(t)
	out, err := getOverview()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), `"jobs":null`) || strings.Contains(string(b), `"runs":null`) ||
		strings.Contains(string(b), `"skips":null`) {
		t.Fatalf("null arrays: %s", b)
	}
	if out["scheduling"] != false {
		t.Fatal("scheduling should be false without a daemon")
	}
}

// a job must run again the next day after having run the day before
func TestDayRollover(t *testing.T) {
	testEnv(t)
	j := mkJob("j", "09:00", nil)
	saveJob(t, []Job{j})
	d := NewDaemon()
	rec := &recorder{}
	d.Exec = rec.exec
	setNow(t, 2026, 12, 24, 9, 5, 0) // Thursday
	d.Tick()
	setNow(t, 2026, 12, 28, 9, 5, 0) // next Monday
	d.Tick()
	if rec.count("schedule") != 2 {
		t.Fatalf("next-day run missing: %v", rec.calls)
	}
}

func TestRetryAttemptsPersisted(t *testing.T) {
	testEnv(t)
	setNow(t, 2026, 12, 24, 9, 5, 0)
	j := mkJob("j", "09:00", func(j *Job) { j.Retries = 2 })
	saveJob(t, []Job{j})
	d := NewDaemon()
	rec := &recorder{}
	d.Exec = rec.exec
	d.Tick()
	d.finishRun(&j, "schedule", 1, "fail", intPtr(1), "", Now(), Now(), "")
	setNow(t, 2026, 12, 24, 9, 8, 0)
	d.Tick()
	d.finishRun(&j, "retry", 2, "fail", intPtr(1), "", Now(), Now(), "")
	setNow(t, 2026, 12, 24, 9, 16, 0) // backoff(2) = 4m -> 9:12 passed
	d.Tick()
	if rec.count("retry") != 2 {
		t.Fatalf("second retry missing: %v", rec.calls)
	}
	if s := loadState()["j"]; s.Attempts != 3 || s.Date != "2026-12-24" {
		t.Fatalf("attempts not persisted: %+v", s)
	}
}

// a job that fails to spawn (bad cwd, missing binary) must retry and notify
func TestSpawnFailureRetriesAndNotifies(t *testing.T) {
	testEnv(t)
	setNow(t, 2026, 12, 24, 9, 5, 0)
	var hookMu sync.Mutex
	hooked := ""
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		hookMu.Lock()
		hooked = fmt.Sprint(body["job"], "/", body["status"], "/", body["log_tail"])
		hookMu.Unlock()
	}))
	defer hook.Close()
	j := mkJob("j", "09:00", func(j *Job) {
		j.Cwd = "/nonexistent-dir-for-test"
		j.Retries = 1
		j.Webhook = &hook.URL
	})
	saveJob(t, []Job{j})
	d := NewDaemon()
	d.Tick() // real spawn fails on cmd.Start (bad cwd)
	runs, _ := LoadRuns()
	if len(runs) != 1 || runs[0].Status != "fail" || runs[0].Error == "" {
		t.Fatalf("spawn failure not recorded: %+v", runs)
	}
	d.mu.Lock()
	_, retry := d.retryAt["j"]
	d.mu.Unlock()
	if !retry {
		t.Fatal("spawn failure did not schedule a retry")
	}
	setNow(t, 2026, 12, 24, 9, 8, 0)
	d.Tick() // retry spawns for real and fails again -> retries exhausted -> webhook
	if s := loadState()["j"]; s.Attempts != 2 {
		t.Fatalf("attempts after retry: %+v", s)
	}
	setNow(t, 2026, 12, 24, 9, 20, 0)
	d.Tick() // attempts exhausted: no more retries
	d.mu.Lock()
	_, retry2 := d.retryAt["j"]
	d.mu.Unlock()
	if retry2 {
		t.Fatal("retried beyond limit")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		hookMu.Lock()
		got := hooked
		hookMu.Unlock()
		if strings.Contains(got, "j/fail") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("webhook not called after retries exhausted: %q", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestKillByPID(t *testing.T) {
	if _, err := os.Stat("/bin/sleep"); err != nil {
		t.Skip("no /bin/sleep")
	}
	testEnv(t)
	j := mkJob("j", "09:00", func(j *Job) { j.Command = []string{"sleep", "30"} })
	saveJob(t, []Job{j})
	d := NewDaemon()
	d.RunNow(&j)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := KillByPID("j"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no running entry with pid found")
		}
		time.Sleep(50 * time.Millisecond)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		runs, _ := LoadRuns()
		if len(runs) > 0 && runs[len(runs)-1].Status != "running" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("killed run never finalized")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRunNowLifecycle(t *testing.T) {
	testEnv(t)
	j := mkJob("j", "09:00", nil)
	saveJob(t, []Job{j})
	d := NewDaemon()
	if err := d.RunNowWait(&j); err != nil {
		t.Fatal(err)
	}
	runs, _ := LoadRuns()
	if len(runs) != 1 || runs[0].Status != "ok" || runs[0].Trigger != "manual" ||
		runs[0].ExitCode == nil || *runs[0].ExitCode != 0 || runs[0].DurationS < 0 {
		t.Fatalf("manual run lifecycle wrong: %+v", runs)
	}
	if s := loadState()["j"]; s.Date != "" {
		t.Fatalf("manual run must not mark the day: %+v", s)
	}
	logLines, err := tailLogLines("j", 10)
	if err != nil || !strings.Contains(strings.Join(logLines, "\n"), "echo hi") {
		t.Fatalf("log tail: %v %v", logLines, err)
	}
}

func TestPruneLogs(t *testing.T) {
	testEnv(t)
	for i := 0; i < logsKeep+5; i++ {
		setNow(t, 2026, 12, 24, 9, 0, i)
		f, path, err := createRunLog("j", Now(), 0)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		_ = path
	}
	entries, _ := os.ReadDir(filepath.Join(LogDir, "j"))
	if len(entries) != logsKeep {
		t.Fatalf("logs not pruned: %d", len(entries))
	}
}

func TestRunsCap(t *testing.T) {
	testEnv(t)
	for i := 0; i < runsMax+5; i++ {
		AppendRun(RunEntry{ID: fmt.Sprint(i), Job: "j", Status: "ok"})
	}
	runs, _ := LoadRuns()
	if len(runs) != runsMax || runs[0].ID != fmt.Sprint(5) {
		t.Fatalf("cap or trim wrong: %d %s", len(runs), runs[0].ID)
	}
}

func TestConcurrentAppends(t *testing.T) {
	testEnv(t)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			AppendRun(RunEntry{ID: fmt.Sprint(i), Job: "j", Status: "ok"})
		}(i)
	}
	wg.Wait()
	runs, err := LoadRuns()
	if err != nil {
		t.Fatalf("corrupted runs.json: %v", err)
	}
	if len(runs) != 50 {
		t.Fatalf("lost concurrent entries: %d", len(runs))
	}
}

func TestNextRunYearBoundary(t *testing.T) {
	testEnv(t)
	var cache map[string]holidayEntry
	readJSON(HolidaysFile, &cache)
	e := cache["CL:2027"]
	e.Dates = append(e.Dates, "2027-01-01")
	e.Names = map[string]string{"2027-01-01": "Año Nuevo"}
	cache["CL:2027"] = e
	writeJSON(HolidaysFile, cache, 0o644)
	j := mkJob("j", "09:00", nil)
	from := time.Date(2026, 12, 31, 10, 0, 0, 0, C().TZ) // after today's slot
	got := NextRun(&j, from)
	if got == nil {
		t.Fatal("no next run")
	}
	// Jan 1 2027 (holiday) Fri, 2-3 weekend -> Monday Jan 4
	if got.Month() != time.January || got.Day() != 4 || got.Weekday() != time.Monday {
		t.Fatalf("year boundary next run: %v", got)
	}
}

func TestRunAtInvalidAt(t *testing.T) {
	testEnv(t)
	j := mkJob("j", "25:99", nil)
	if !RunAt(&j, time.Date(2026, 12, 24, 9, 0, 0, 0, C().TZ)).IsZero() {
		t.Fatal("invalid at must yield zero time (job never matches)")
	}
}

func TestCorruptJobsFileDoesNotCrashTick(t *testing.T) {
	testEnv(t)
	if err := os.WriteFile(JobsFile, []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	setNow(t, 2026, 12, 24, 9, 5, 0)
	NewDaemon().Tick() // must warn, not panic
}
