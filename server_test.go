package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type api struct {
	t    *testing.T
	base string
}

func (a api) do(method, path, body string, hdr map[string]string) (int, map[string]any, []byte) {
	a.t.Helper()
	req, err := http.NewRequest(method, a.base+path, strings.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return resp.StatusCode, out, raw
}

func testServer(t *testing.T) api {
	t.Helper()
	testEnv(t)
	mux := buildMux()
	srv := httptest.NewServer(authMiddleware(mux))
	t.Cleanup(srv.Close)
	return api{t: t, base: srv.URL}
}

func TestAPIPatchValidation(t *testing.T) {
	a := testServer(t)
	a.do("POST", "/api/jobs", `{"name":"j","at":"09:00","command":"echo hi"}`, nil)
	for _, tc := range []struct{ body, why string }{
		{`{"at":"25:00"}`, "bad at"},
		{`{"days":"fry"}`, "bad days"},
		{`{"jitter":-5}`, "negative jitter"},
		{`{"retries":-1}`, "negative retries"},
		{`{"command":""}`, "empty command"},
		{`{"unknown_field":1}`, "unknown field"},
	} {
		code, out, _ := a.do("PATCH", "/api/jobs/j", tc.body, nil)
		if code != 400 {
			t.Fatalf("%s: want 400 got %d (%v)", tc.why, code, out)
		}
	}
	j, _ := FindJob("j")
	if j.At != "09:00" || j.Jitter != 120 || fmt.Sprint(j.Command) != "[echo hi]" {
		t.Fatalf("failed patches must not change the job: %+v", j)
	}
}

func TestAPIPatchDockerAndFields(t *testing.T) {
	a := testServer(t)
	a.do("POST", "/api/jobs", `{"name":"j","at":"09:00","command":"echo hi"}`, nil)
	code, _, _ := a.do("PATCH", "/api/jobs/j", `{
		"docker": {"image": "python:3.12", "volumes": ["/h:/c"], "network": "host",
		           "workdir": "/c", "env": {"K": "V"}},
		"env": {"A": "B"}, "cwd": "/tmp", "timeout": 60, "retries": 2,
		"catch_up": true, "webhook": "http://x/y", "skip_holidays": false,
		"command": "echo 'a b'"
	}`, nil)
	if code != 200 {
		t.Fatalf("patch docker: %d", code)
	}
	j, _ := FindJob("j")
	if j.Docker == nil || j.Docker.Image != "python:3.12" || len(j.Docker.Volumes) != 1 ||
		j.Docker.Network != "host" || j.Docker.Workdir != "/c" || j.Docker.Env["K"] != "V" {
		t.Fatalf("docker patch wrong: %+v", j.Docker)
	}
	if j.Env["A"] != "B" || j.Cwd != "/tmp" || j.Timeout != 60 || j.Retries != 2 ||
		!j.CatchUp || j.Webhook == nil || *j.Webhook != "http://x/y" || j.SkipsHolidays() {
		t.Fatalf("field patch wrong: %+v", j)
	}
	if fmt.Sprint(j.Command) != "[echo a b]" {
		t.Fatalf("quoted command: %v", j.Command)
	}
	code, _, _ = a.do("PATCH", "/api/jobs/j", `{"docker": null}`, nil)
	if code != 200 {
		t.Fatalf("docker null: %d", code)
	}
	j, _ = FindJob("j")
	if j.Docker != nil {
		t.Fatal("docker not removed")
	}
}

func TestAPIAddJobDocker(t *testing.T) {
	a := testServer(t)
	code, out, _ := a.do("POST", "/api/jobs", `{"name":"db","at":"23:00","command":"ls -la",
		"docker": {"image": "python:3.12", "volumes": ["/a:/b"]}}`, nil)
	if code != 201 {
		t.Fatalf("add docker job: %d %v", code, out)
	}
	j, err := FindJob("db")
	if err != nil || j.Docker == nil || j.Docker.Image != "python:3.12" || len(j.Command) != 2 {
		t.Fatalf("docker job stored wrong: %+v %v", j, err)
	}
}

func TestAPILogsEndpoint(t *testing.T) {
	a := testServer(t)
	a.do("POST", "/api/jobs", `{"name":"j","command":"echo hi"}`, nil)
	f, _, err := createRunLog("j", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, "line1")
	fmt.Fprintln(f, "line2")
	f.Close()
	code, out, _ := a.do("GET", "/api/jobs/j/logs?n=1", "", nil)
	if code != 200 {
		t.Fatalf("logs: %d", code)
	}
	lines := out["lines"].([]any)
	if len(lines) != 1 || !strings.Contains(lines[0].(string), "line2") {
		t.Fatalf("log tail wrong: %v", lines)
	}
	code, _, _ = a.do("GET", "/api/jobs/ghost/logs", "", nil)
	if code != 404 {
		t.Fatalf("unknown job logs: %d", code)
	}
}

func TestAPIRunKillEndpoints(t *testing.T) {
	if _, err := os.Stat("/bin/sleep"); err != nil {
		t.Skip("no /bin/sleep")
	}
	a := testServer(t)
	a.do("POST", "/api/jobs", `{"name":"j","command":"sleep 30"}`, nil)
	daemonP.Store(NewDaemon())
	t.Cleanup(func() { daemonP.Store(nil) })
	code, out, _ := a.do("POST", "/api/jobs/j/run", "", nil)
	if code != 200 {
		t.Fatalf("run: %d %v", code, out)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, ov, _ := a.do("GET", "/api/overview", "", nil)
		jobs := ov["jobs"].([]any)
		if jobs[0].(map[string]any)["running"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job not marked running")
		}
		time.Sleep(30 * time.Millisecond)
	}
	code, _, _ = a.do("POST", "/api/jobs/j/kill", "", nil)
	if code != 200 {
		t.Fatal("kill failed")
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, ov, _ := a.do("GET", "/api/overview", "", nil)
		j := ov["jobs"].([]any)[0].(map[string]any)
		if j["running"] == false && j["status"] == "fail" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("kill not finalized: %v", j)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAPIRunWithoutScheduler(t *testing.T) {
	a := testServer(t)
	a.do("POST", "/api/jobs", `{"name":"j","command":"echo hi"}`, nil)
	code, out, _ := a.do("POST", "/api/jobs/j/run", "", nil)
	if code != 409 {
		t.Fatalf("run without scheduler: %d %v", code, out)
	}
	code, _, _ = a.do("POST", "/api/jobs/j/kill", "", nil)
	if code != 409 {
		t.Fatalf("kill without scheduler: %d", code)
	}
}

func TestAPISkipValidation(t *testing.T) {
	a := testServer(t)
	code, _, _ := a.do("POST", "/api/skip", `{"date":"31-12-2026"}`, nil)
	if code != 400 {
		t.Fatalf("bad skip date: %d", code)
	}
	code, _, _ = a.do("POST", "/api/skip", `not json`, nil)
	if code != 400 {
		t.Fatalf("bad json: %d", code)
	}
}

func TestAPIAuthQueryParam(t *testing.T) {
	testEnv(t)
	setToken("sekrit")
	t.Cleanup(func() { setToken("") })
	mux := buildMux()
	srv := httptest.NewServer(authMiddleware(mux))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/overview?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("query param token rejected")
	}
	resp, err = http.Get(srv.URL + "/api/overview?token=wrong")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatal("wrong query token accepted")
	}
}

func TestAPIRmMissing(t *testing.T) {
	a := testServer(t)
	code, _, _ := a.do("DELETE", "/api/jobs/ghost", "", nil)
	if code != 404 {
		t.Fatalf("rm ghost: %d", code)
	}
}

func TestBuildExecEnvSecrets(t *testing.T) {
	testEnv(t)
	if err := SaveSecrets(map[string]string{"TOK": "xyz"}); err != nil {
		t.Fatal(err)
	}
	j := mkJob("j", "09:00", func(j *Job) { j.Env = map[string]string{"T": "${SECRET.TOK}"} })
	_, env, _, err := buildExec(&j)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range env {
		if e == "T=xyz" {
			found = true
		}
	}
	if !found {
		t.Fatalf("env secret not substituted: %v", env)
	}
	j.Env = map[string]string{"T": "${SECRET.MISSING}"}
	if _, _, _, err := buildExec(&j); err == nil {
		t.Fatal("missing secret in env must fail")
	}
	j.Docker = &DockerSpec{}
	if _, _, _, err := buildExec(&j); err == nil || !strings.Contains(err.Error(), "image") {
		t.Fatalf("docker without image: %v", err)
	}
}

func TestCLIFunctions(t *testing.T) {
	testEnv(t)
	LoadConfig()
	cmdAdd([]string{"--at", "09:00", "--retries", "3", "--env", "K=V"}, []string{"echo", "hi"}, "job1")
	j, err := FindJob("job1")
	if err != nil || j.At != "09:00" || j.Retries != 3 || j.Env["K"] != "V" || fmt.Sprint(j.Command) != "[echo hi]" {
		t.Fatalf("cli add wrong: %+v %v", j, err)
	}
	cmdToggle("off", []string{"job1"})
	if FindJobMust(t, "job1").IsEnabled() {
		t.Fatal("toggle off failed")
	}
	cmdToggle("on", []string{"job1"})
	cmdSkip("skip", []string{"2026-12-31"})
	if !LoadSkips()["2026-12-31"] {
		t.Fatal("cli skip failed")
	}
	cmdList() // smoke
	cmdNext() // smoke
	cmdRm([]string{"job1"})
	if _, err := FindJob("job1"); err == nil {
		t.Fatal("cli rm failed")
	}
	// config write-back via detection (locale env)
	os.Remove(ConfigFile)
	t.Setenv("LC_ALL", "es_CL.UTF-8")
	t.Setenv("CRONRUN_COUNTRY", "")
	cmdConfig(nil)
	var cfg Config
	if err := readJSON(ConfigFile, &cfg); err != nil || cfg.Country != "CL" {
		t.Fatalf("config detection write-back: %v %+v", err, cfg)
	}
}

func FindJobMust(t *testing.T, name string) *Job {
	t.Helper()
	j, err := FindJob(name)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestRenameJob(t *testing.T) {
	a := testServer(t)
	if err := SaveJobs([]Job{{Name: "old", Command: []string{"echo", "two words"}}, {Name: "taken"}}); err != nil {
		t.Fatal(err)
	}
	entry := StateEntry{Date: "2026-12-28", Attempts: 2}
	if err := saveState(State{"old": entry}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"name":"taken"}`, 409},
		{`{"name":".."}`, 400},
		{`{"name":"bad/name"}`, 400},
		{`{"name":"after","at":"25:00"}`, 400},
		{`{"name":"after","at":"12:30"}`, 200},
	} {
		code, _, raw := a.do("PATCH", "/api/jobs/old", tc.body, nil)
		if code != tc.want {
			t.Fatalf("%s: %d %s", tc.body, code, raw)
		}
	}
	j, err := FindJob("after")
	if err != nil || j.At != "12:30" || len(j.Command) != 2 || j.Command[1] != "two words" || loadState()["after"] != entry {
		t.Fatalf("rename lost job data: %+v %v", j, err)
	}
	if _, err := FindJob("old"); err == nil {
		t.Fatal("old job still present")
	}
	AppendRun(RunEntry{Job: "after", Status: "running"})
	if code, _, _ := a.do("PATCH", "/api/jobs/after", `{"name":"other"}`, nil); code != 409 {
		t.Fatal(code)
	}
}

func TestPauseOneJobForDay(t *testing.T) {
	a := testServer(t)
	setNow(t, 2026, 12, 28, 8, 0, 0)
	one := mkJob("one", "09:00", func(j *Job) { j.CatchUp = true; j.Retries = 2 })
	two := mkJob("two", "09:00", nil)
	saveJob(t, []Job{one, two})
	patch := func(body string, want int) {
		t.Helper()
		if code, _, raw := a.do("PATCH", "/api/jobs/one", body, nil); code != want {
			t.Fatalf("%d: %s", code, raw)
		}
	}
	patch(`{"date_pause":{"date":"2026-02-30","paused":true}}`, 400)
	patch(`{"date_pause":{"date":"2026-12-28"}}`, 400)
	for range 2 {
		patch(`{"date_pause":{"date":"2026-12-28","paused":true}}`, 200)
	}
	j := FindJobMust(t, "one")
	if len(j.SkipDates) != 1 || NextRun(j, Now()).Day() != 29 {
		t.Fatalf("unexpected pause: %+v", j)
	}
	day := getCalendar(2026, 12)["days"].([]map[string]any)[27]
	if fmt.Sprint(day["paused"]) != "[one]" || fmt.Sprint(day["projected"]) != "[two]" {
		t.Fatal(day)
	}
	setNow(t, 2026, 12, 28, 9, 1, 0)
	d := NewDaemon()
	rec := &recorder{}
	d.Exec = rec.exec
	d.retryAt["one"] = Now().Add(-time.Minute)
	d.Tick()
	if len(rec.calls) != 1 || !strings.HasPrefix(rec.calls[0], "two:schedule:") {
		t.Fatal(rec.calls)
	}
	patch(`{"date_pause":{"date":"2026-12-28","paused":false}}`, 200)
	if FindJobMust(t, "one").pausedOn("2026-12-28") {
		t.Fatal("pause still present")
	}
}
