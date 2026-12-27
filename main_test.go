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

// testEnv points every state file at a temp dir with a CL/Santiago config and
// a fresh holiday cache (no network), and resets the fake clock on cleanup.
func testEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	ConfigFile = filepath.Join(dir, "config.json")
	JobsFile = filepath.Join(dir, "jobs.json")
	StateFile = filepath.Join(dir, "state.json")
	HolidaysFile = filepath.Join(dir, "holidays.json")
	SkipFile = filepath.Join(dir, "skip.json")
	RunsFile = filepath.Join(dir, "runs.json")
	SecretsFile = filepath.Join(dir, "secrets.json")
	LockFile = filepath.Join(dir, "daemon.lock")
	LogDir = filepath.Join(dir, "logs")
	if err := os.WriteFile(ConfigFile, []byte(`{"country":"CL","tz":"America/Santiago"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	year := time.Now().Year()
	cache := map[string]holidayEntry{}
	for _, y := range []int{year, year + 1} {
		cache[fmt.Sprintf("CL:%d", y)] = holidayEntry{
			Dates: []string{fmt.Sprintf("%d-12-25", y)}, Names: map[string]string{fmt.Sprintf("%d-12-25", y): "Navidad"},
			Fetched: time.Now().Format("2006-01-02"),
		}
	}
	writeJSON(HolidaysFile, cache, 0o644)
	LoadConfig()
	if C().Country != "CL" || C().TZ.String() != "America/Santiago" {
		t.Fatalf("config not loaded: %s %s", C().Country, C().TZ)
	}
	t.Cleanup(func() {
		SetNowFn(time.Now)
		warned = map[string]bool{}
	})
}

func setNow(t *testing.T, y int, mo time.Month, d, h, m, s int) {
	t.Helper()
	SetNowFn(func() time.Time { return time.Date(y, mo, d, h, m, s, 0, C().TZ) })
}

func mkJob(name, at string, mut func(*Job)) Job {
	j := Job{Name: name, At: at, Jitter: 0, Days: "mon-fri", Command: []string{"echo", "hi"}}
	if mut != nil {
		mut(&j)
	}
	return j
}

func saveJob(t *testing.T, jobs []Job) {
	t.Helper()
	if err := SaveJobs(jobs); err != nil {
		t.Fatal(err)
	}
}

func TestParseDays(t *testing.T) {
	for spec, want := range map[string][]int{
		"mon-fri": {0, 1, 2, 3, 4}, "sat,sun": {5, 6}, "all": {0, 1, 2, 3, 4, 5, 6},
	} {
		got, err := ParseDays(spec)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range want {
			if !got[d] {
				t.Errorf("%s: missing %d", spec, d)
			}
		}
	}
	for _, bad := range []string{"monday", "fry", ""} {
		if _, err := ParseDays(bad); err == nil {
			t.Errorf("ParseDays(%q) should fail", bad)
		}
	}
}

func TestParseAt(t *testing.T) {
	if h, m, _ := ParseAt("9:05"); h != 9 || m != 5 {
		t.Fatal("9:05 failed")
	}
	for _, bad := range []string{"24:00", "9:60", "abc", ""} {
		if _, _, err := ParseAt(bad); err == nil {
			t.Errorf("ParseAt(%q) should fail", bad)
		}
	}
}

func TestSplitQuoted(t *testing.T) {
	got, err := SplitQuoted(`echo "hello world" 'a b' plain`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"echo", "hello world", "a b", "plain"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}
	if _, err := SplitQuoted(`echo "unterminated`); err == nil {
		t.Fatal("unterminated quote should fail")
	}
}

func TestSubstituteSecrets(t *testing.T) {
	out, err := substitute("token ${SECRET.TOK} and ${SECRET.GONE}", map[string]string{"TOK": "xyz"})
	if err == nil || !strings.Contains(err.Error(), "GONE") {
		t.Fatalf("want missing-secret error, got %v / %q", err, out)
	}
	out, err = substitute("token ${SECRET.TOK}", map[string]string{"TOK": "xyz"})
	if err != nil || out != "token xyz" {
		t.Fatalf("got %q %v", out, err)
	}
}

func TestRunAtJitter(t *testing.T) {
	testEnv(t)
	j := mkJob("j", "09:00", func(j *Job) { j.Jitter = 120 })
	day := time.Date(2026, 12, 24, 12, 0, 0, 0, C().TZ)
	t1 := RunAt(&j, day)
	t2 := RunAt(&j, day)
	if !t1.Equal(t2) {
		t.Fatal("jitter must be deterministic per day")
	}
	base := time.Date(2026, 12, 24, 9, 0, 0, 0, C().TZ)
	if d := t1.Sub(base); d > 120*time.Second || d < -120*time.Second {
		t.Fatalf("jitter out of range: %v", d)
	}
	j.Jitter = 0
	if !RunAt(&j, day).Equal(base) {
		t.Fatal("jitter 0 must be exact")
	}
}

func TestStateLegacyCompat(t *testing.T) {
	testEnv(t)
	if err := os.WriteFile(StateFile, []byte(`{"j":"2026-12-24"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := loadState()
	if s["j"].Date != "2026-12-24" {
		t.Fatalf("legacy state: %+v", s)
	}
	s["j"] = StateEntry{Date: "2026-12-24", Attempts: 2}
	saveState(s)
	s2 := loadState()
	if s2["j"].Attempts != 2 {
		t.Fatalf("state roundtrip: %+v", s2)
	}
}

type recorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recorder) exec(j *Job, trigger string, attempt int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, fmt.Sprintf("%s:%s:%d", j.Name, trigger, attempt))
	return nil
}

func (r *recorder) count(trigger string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if strings.HasSuffix(c, ":"+trigger) || strings.Contains(c, ":"+trigger+":") {
			n++
		}
	}
	return n
}

// thu = 2026-12-24, fri 25 = holiday, sat 26, sun 27.
func TestTickDecisions(t *testing.T) {
	testEnv(t)
	setNow(t, 2026, 12, 24, 9, 5, 0) // Thursday 09:05
	j := mkJob("j", "09:00", nil)
	saveJob(t, []Job{j})
	d := NewDaemon()
	rec := &recorder{}
	d.Exec = rec.exec

	d.Tick()
	if rec.count("schedule") != 1 {
		t.Fatalf("want 1 scheduled run, got %v", rec.calls)
	}
	d.Tick() // state marks today -> no double run
	if rec.count("schedule") != 1 {
		t.Fatalf("double run: %v", rec.calls)
	}
	setNow(t, 2026, 12, 24, 9, 16, 0)
	d.Tick() // beyond grace
	if rec.count("schedule") != 1 {
		t.Fatal("ran beyond grace window")
	}
	setNow(t, 2026, 12, 24, 8, 59, 0)
	d.Tick()
	if rec.count("schedule") != 1 {
		t.Fatal("ran early")
	}
	if err := SaveSkips([]string{"2026-12-24"}); err != nil {
		t.Fatal(err)
	}
	setNow(t, 2026, 12, 24, 9, 5, 0)
	d.Tick()
	if rec.count("schedule") != 1 {
		t.Fatal("ran on manually skipped day")
	}
	SaveSkips(nil)
	state := loadState()
	state["j"] = StateEntry{Date: "2020-01-01"}
	saveState(state)
	setNow(t, 2026, 12, 27, 9, 5, 0) // Sunday
	d.Tick()
	if rec.count("schedule") != 1 {
		t.Fatal("ran on a Sunday")
	}
	setNow(t, 2026, 12, 25, 9, 5, 0) // holiday
	d.Tick()
	if rec.count("schedule") != 1 {
		t.Fatal("ran on a holiday")
	}
	state = loadState()
	state["j"] = StateEntry{Date: "2020-01-01"}
	saveState(state)
	setNow(t, 2026, 12, 25, 9, 5, 0)
	j.SkipHolidays = boolPtr(false)
	saveJob(t, []Job{j})
	d.Tick()
	if rec.count("schedule") != 2 {
		t.Fatal("--no-skip-holidays did not run on holiday")
	}
	off := false
	j2 := mkJob("j2", "09:00", func(j *Job) { j.Enabled = &off })
	saveJob(t, []Job{j, j2})
	d.Tick()
	if rec.count("schedule") != 2 {
		t.Fatal("disabled job ran")
	}
}

func TestCatchUp(t *testing.T) {
	testEnv(t)
	setNow(t, 2026, 12, 24, 12, 0, 0) // 09:00 slot already passed
	j := mkJob("j", "09:00", func(j *Job) { j.CatchUp = true })
	saveJob(t, []Job{j})
	d := NewDaemon()
	rec := &recorder{}
	d.Exec = rec.exec
	d.Tick()
	if rec.count("catch_up") != 1 {
		t.Fatalf("catch-up did not fire: %v", rec.calls)
	}
	d.Tick()
	if rec.count("catch_up") != 1 {
		t.Fatal("catch-up fired twice")
	}
}

func TestRetriesAndNotify(t *testing.T) {
	testEnv(t)
	setNow(t, 2026, 12, 24, 9, 5, 0)
	var hookURL string
	var hookMu sync.Mutex
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		hookMu.Lock()
		hookURL = fmt.Sprint(body["job"], "/", body["status"])
		hookMu.Unlock()
	}))
	defer hook.Close()
	j := mkJob("j", "09:00", func(j *Job) {
		j.Retries = 1
		j.Webhook = &hook.URL
	})
	saveJob(t, []Job{j})
	d := NewDaemon()
	rec := &recorder{}
	d.Exec = rec.exec
	d.Tick()
	if rec.count("schedule") != 1 {
		t.Fatalf("first run missing: %v", rec.calls)
	}
	d.finishRun(&j, "schedule", 1, "fail", intPtr(1), "", Now(), Now(), "")
	setNow(t, 2026, 12, 24, 9, 8, 0) // past backoff(1)=2m
	d.Tick()
	if rec.count("retry") != 1 {
		t.Fatalf("retry did not fire: %v", rec.calls)
	}
	d.finishRun(&j, "retry", 2, "fail", intPtr(1), "", Now(), Now(), "")
	setNow(t, 2026, 12, 24, 9, 20, 0)
	d.Tick()
	if rec.count("retry") != 1 {
		t.Fatal("retried beyond limit")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		hookMu.Lock()
		got := hookURL
		hookMu.Unlock()
		if got == "j/fail" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("webhook not called after retries exhausted")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func intPtr(i int) *int { return &i }

func TestTimeoutKill(t *testing.T) {
	if _, err := os.Stat("/bin/sleep"); err != nil {
		t.Skip("no /bin/sleep")
	}
	testEnv(t)
	j := mkJob("j", "09:00", func(j *Job) { j.Timeout = 1; j.Command = []string{"sleep", "30"} })
	saveJob(t, []Job{j})
	d := NewDaemon()
	setNow(t, 2026, 12, 24, 9, 0, 0)
	d.Tick()
	deadline := time.Now().Add(15 * time.Second)
	for {
		runs, _ := LoadRuns()
		if len(runs) > 0 && runs[len(runs)-1].Status == "timeout" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run not marked timeout: %+v", runs)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if d.Running("j") {
		t.Fatal("child still tracked after timeout")
	}
}

func TestHolidayCacheOffline(t *testing.T) {
	testEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]string{
			{"date": "2026-12-25", "localName": "Navidad"},
			{"date": "2027-01-01", "localName": "Año Nuevo"},
		})
	}))
	defer srv.Close()
	oldURL := nagerURL
	t.Cleanup(func() { nagerURL = oldURL })
	nagerURL = srv.URL + "/%d/%s"
	got := HolidayDates(2026)
	if !got["2026-12-25"] {
		t.Fatalf("fetched holidays: %v", got)
	}
	var cache map[string]holidayEntry
	readJSON(HolidaysFile, &cache)
	if cache["CL:2026"].Names["2026-12-25"] != "Navidad" {
		t.Fatal("names not cached")
	}
	nagerURL = "http://127.0.0.1:1/%d/%s" // unreachable
	if !HolidayDates(2026)["2026-12-25"] {
		t.Fatal("cache did not survive offline")
	}
	// a different country must not read CL entries
	C().Country = "AR"
	if HolidayDates(2026)["2026-12-25"] {
		t.Fatal("cross-country cache leak")
	}
	C().Country = "CL"
}

func TestSecretsFilePerms(t *testing.T) {
	testEnv(t)
	if err := SaveSecrets(map[string]string{"K": "v"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(SecretsFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets perms: %v", info.Mode().Perm())
	}
}

func TestServerAPI(t *testing.T) {
	testEnv(t)
	mux := buildMux()
	srv := httptest.NewServer(authMiddleware(mux))
	defer srv.Close()
	post := func(method, path, body string) (*http.Response, map[string]any) {
		var rd *strings.Reader
		if body == "" {
			rd = strings.NewReader("")
		} else {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}

	resp, _ := post("POST", "/api/jobs", `{"name":"j","at":"09:00","command":"echo hi"}`)
	if resp.StatusCode != 201 {
		t.Fatalf("add job: %s", resp.Status)
	}
	resp, _ = post("POST", "/api/jobs", `{"name":"j","command":"x"}`)
	if resp.StatusCode != 409 {
		t.Fatalf("duplicate: %s", resp.Status)
	}
	resp, _ = post("POST", "/api/jobs", `{"name":"bad","at":"25:00","command":"x"}`)
	if resp.StatusCode != 400 {
		t.Fatalf("bad time: %s", resp.Status)
	}
	resp, out := post("GET", "/api/overview", "")
	if resp.StatusCode != 200 {
		t.Fatalf("overview: %s", resp.Status)
	}
	jobs := out["jobs"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["name"] != "j" {
		t.Fatalf("overview jobs: %v", out)
	}
	resp, _ = post("PATCH", "/api/jobs/j", `{"enabled":false,"jitter":300,"command":"echo bye"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("patch: %s", resp.Status)
	}
	j, _ := FindJob("j")
	if j.IsEnabled() || j.Jitter != 300 || fmt.Sprint(j.Command) != "[echo bye]" {
		t.Fatalf("patch not applied: %+v", j)
	}
	// skip day + calendar shows it and the holiday name
	post("POST", "/api/skip", `{"date":"2026-12-31"}`)
	resp, out = post("GET", "/api/calendar?year=2026&month=12", "")
	days := out["days"].([]any)
	var dec31, dec25 map[string]any
	for _, d := range days {
		m := d.(map[string]any)
		if m["date"] == "2026-12-31" {
			dec31 = m
		}
		if m["date"] == "2026-12-25" {
			dec25 = m
		}
	}
	if dec31["skip"] != true {
		t.Fatalf("skip flag missing: %v", dec31)
	}
	if dec25["holiday"] != "Navidad" {
		t.Fatalf("holiday name missing: %v", dec25)
	}
	resp, _ = post("DELETE", "/api/skip/2026-12-31", "")
	if resp.StatusCode != 200 {
		t.Fatalf("unskip: %s", resp.Status)
	}
	// secrets: write-only, never echoed
	req, _ := http.NewRequest("PUT", srv.URL+"/api/secrets/TOK", strings.NewReader(`{"value":"s3cret"}`))
	http.DefaultClient.Do(req)
	req, _ = http.NewRequest("GET", srv.URL+"/api/secrets", nil)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var names []any
	json.NewDecoder(resp2.Body).Decode(&names)
	resp2.Body.Close()
	if len(names) != 1 || names[0].(string) != "TOK" {
		t.Fatalf("secret names: %v", names)
	}
	if b, _ := json.Marshal(names); strings.Contains(string(b), "s3cret") {
		t.Fatal("secret value leaked")
	}
	j.Command = []string{"echo", "${SECRET.TOK}"}
	SaveJobs([]Job{*j})
	argv, _, _, err := buildExec(j)
	if err != nil || argv[1] != "s3cret" {
		t.Fatalf("secret substitution: %v %v", argv, err)
	}
	// auth
	resp, _ = post("DELETE", "/api/jobs/j", "")
	if resp.StatusCode != 200 {
		t.Fatalf("rm: %s", resp.Status)
	}
}

func TestServerAuth(t *testing.T) {
	testEnv(t)
	setToken("sekrit")
	t.Cleanup(func() { setToken("") })
	mux := buildMux()
	srv := httptest.NewServer(authMiddleware(mux))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal("api without token should be 401")
	}
	resp, err = http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("home page should stay reachable")
	}
	req, _ := http.NewRequest("GET", srv.URL+"/api/overview", nil)
	req.Header.Set("Authorization", "Bearer sekrit")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("bearer token rejected")
	}
}

func TestDockerArgs(t *testing.T) {
	j := mkJob("j", "09:00", func(j *Job) {
		j.Docker = &DockerSpec{
			Image: "python:3.12", Volumes: []string{"/h:/c"}, Network: "host",
			Env: map[string]string{"K": "v"},
		}
		j.Command = []string{"python", "-c", "print(1)"}
	})
	argv := dockerArgs(&j, map[string]string{})
	if argv[0] != "docker" || argv[1] != "run" || argv[2] != "--rm" || argv[3] != "--name" ||
		!strings.HasPrefix(argv[4], "cronrun-j-") {
		t.Fatalf("docker name prefix missing: %v", argv)
	}
	want := []string{"-v", "/h:/c", "--network", "host", "-e", "K=v", "python:3.12", "python", "-c", "print(1)"}
	if fmt.Sprint(argv[5:]) != fmt.Sprint(want) {
		t.Fatalf("docker args: %v", argv)
	}
}
