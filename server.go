package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed webui.html
var webFS embed.FS

var (
	daemonP atomic.Pointer[Daemon]
	tokenV  atomic.Value // string
)

func getDaemon() *Daemon { return daemonP.Load() }

func setToken(t string) { tokenV.Store(t) }

func getToken() string {
	t, _ := tokenV.Load().(string)
	return t
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type apiError struct {
	code int
	msg  string
}

func eerr(code int, format string, a ...any) *apiError {
	return &apiError{code, fmt.Sprintf(format, a...)}
}

func buildMux() http.Handler {
	mux := http.NewServeMux()
	html, err := webFS.ReadFile("webui.html")
	if err != nil {
		fatal("%v", err)
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(html)
	})
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		replyJSON(w, http.StatusOK, map[string]any{"ok": true, "tz": C().TZ.String(), "country": C().Country})
	})
	mux.HandleFunc("GET /api/overview", func(w http.ResponseWriter, r *http.Request) {
		out, err := getOverview()
		if err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /api/calendar", func(w http.ResponseWriter, r *http.Request) {
		year, errY := strconv.Atoi(r.URL.Query().Get("year"))
		month, errM := strconv.Atoi(r.URL.Query().Get("month"))
		n := time.Now().In(C().TZ)
		if errY != nil {
			year = n.Year()
		}
		if errM != nil || month < 1 || month > 12 {
			month = int(n.Month())
		}
		replyJSON(w, http.StatusOK, getCalendar(year, month))
	})
	mux.HandleFunc("POST /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			replyJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		if err := apiAddJob(body); err != nil {
			replyJSON(w, err.code, map[string]string{"error": err.msg})
			return
		}
		replyJSON(w, http.StatusCreated, map[string]bool{"ok": true})
	})
	mux.HandleFunc("PATCH /api/jobs/{name}", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			replyJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		if err := apiPatchJob(r.PathValue("name"), body); err != nil {
			replyJSON(w, err.code, map[string]string{"error": err.msg})
			return
		}
		replyJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("DELETE /api/jobs/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := apiRemoveJob(r.PathValue("name")); err != nil {
			replyJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/jobs/{name}/run", func(w http.ResponseWriter, r *http.Request) {
		j, err := FindJob(r.PathValue("name"))
		if err != nil {
			replyJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if getDaemon() == nil {
			replyJSON(w, http.StatusConflict, map[string]string{"error": "UI is not scheduling; no daemon running"})
			return
		}
		if err := getDaemon().RunNow(j); err != nil {
			replyJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /api/jobs/{name}/kill", func(w http.ResponseWriter, r *http.Request) {
		if getDaemon() == nil {
			replyJSON(w, http.StatusConflict, map[string]string{"error": "no daemon running"})
			return
		}
		if err := getDaemon().Kill(r.PathValue("name")); err != nil {
			replyJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/jobs/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		n := 100
		if v, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && v > 0 && v <= 5000 {
			n = v
		}
		lines, err := tailLogLines(r.PathValue("name"), n)
		if err != nil {
			replyJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, map[string]any{"lines": lines})
	})
	mux.HandleFunc("POST /api/skip", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Date string `json:"date"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !dateRe.MatchString(body.Date) {
			replyJSON(w, http.StatusBadRequest, map[string]string{"error": "bad date (YYYY-MM-DD)"})
			return
		}
		if _, err := time.Parse("2006-01-02", body.Date); err != nil {
			replyJSON(w, http.StatusBadRequest, map[string]string{"error": "bad date (YYYY-MM-DD)"})
			return
		}
		skips := LoadSkips()
		skips[body.Date] = true
		list := make([]string, 0, len(skips))
		for d := range skips {
			list = append(list, d)
		}
		SaveSkips(list)
		replyJSON(w, http.StatusOK, map[string]any{"skips": sortedKeys(skips)})
	})
	mux.HandleFunc("DELETE /api/skip/{date}", func(w http.ResponseWriter, r *http.Request) {
		d := r.PathValue("date")
		skips := LoadSkips()
		delete(skips, d)
		list := make([]string, 0, len(skips))
		for k := range skips {
			list = append(list, k)
		}
		SaveSkips(list)
		replyJSON(w, http.StatusOK, map[string]any{"skips": sortedKeys(skips)})
	})
	mux.HandleFunc("GET /api/secrets", func(w http.ResponseWriter, r *http.Request) {
		secrets, err := loadSecrets()
		if err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, sortedKeys(secrets))
	})
	mux.HandleFunc("PUT /api/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			replyJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		secrets, err := loadSecrets()
		if err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		secrets[r.PathValue("name")] = body.Value
		if err := SaveSecrets(secrets); err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		replyJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("DELETE /api/secrets/{name}", func(w http.ResponseWriter, r *http.Request) {
		secrets, err := loadSecrets()
		if err != nil {
			replyJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		delete(secrets, r.PathValue("name"))
		SaveSecrets(secrets)
		replyJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	var h http.Handler = mux
	return h
}

var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func replyJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func getOverview() (map[string]any, error) {
	LoadConfig()
	n := time.Now().In(C().TZ)
	jobs, err := LoadJobs()
	if err != nil {
		return nil, err
	}
	state := loadState()
	runs, _ := LoadRuns()
	if runs == nil {
		runs = []RunEntry{}
	}
	lastStatus := map[string]string{}
	for i := len(runs) - 1; i >= 0; i-- {
		if _, ok := lastStatus[runs[i].Job]; !ok && runs[i].Status != "running" {
			lastStatus[runs[i].Job] = runs[i].Status
		}
	}
	out := []map[string]any{}
	for i := range jobs {
		j := &jobs[i]
		next := ""
		if t := NextRun(j, n); t != nil {
			next = t.Format(time.RFC3339)
		}
		out = append(out, map[string]any{
			"name": j.Name, "at": j.At, "jitter": j.Jitter,
			"days": j.Days, "skip_holidays": j.SkipsHolidays(), "enabled": j.IsEnabled(),
			"command": strings.Join(j.Command, " "), "env": j.Env, "cwd": j.Cwd,
			"timeout": j.TimeoutSecs(), "retries": j.Retries, "docker": j.Docker,
			"webhook": j.Webhook, "catch_up": j.CatchUp,
			"next": next, "last": state[j.Name].Date, "emoji": j.Emoji, "color": j.Color,
			"status": lastStatus[j.Name], "running": getDaemon() != nil && getDaemon().Running(j.Name),
		})
	}
	recent := runs
	if len(recent) > 50 {
		recent = recent[len(recent)-50:]
	}
	// newest first
	for i, k := 0, len(recent)-1; i < k; i, k = i+1, k-1 {
		recent[i], recent[k] = recent[k], recent[i]
	}
	return map[string]any{
		"country": C().Country, "tz": C().TZ.String(), "now": n.Format(time.RFC3339Nano),
		"jobs": out, "skips": sortedKeys(LoadSkips()), "runs": recent,
		"scheduling": getDaemon() != nil,
	}, nil
}

type runMark struct {
	Job    string `json:"job"`
	Status string `json:"status"`
}

func getCalendar(year, month int) map[string]any {
	HolidayDates(year)
	names := HolidayNames(year)
	skips := LoadSkips()
	jobs, _ := LoadJobs()
	now := Now().In(C().TZ)
	today := now.Format("2006-01-02")

	ran := map[string][]runMark{}
	runs, _ := LoadRuns()
	for _, r := range runs {
		iso := r.Ts
		if iso == "" {
			iso = r.Start
		}
		if len(iso) < 10 {
			continue
		}
		iso = iso[:10]
		ran[iso] = append(ran[iso], runMark{Job: r.Job, Status: r.Status})
	}

	hol := HolidayDates(year)
	meta := []map[string]any{}
	for i := range jobs {
		color, emoji := jobs[i].Visual()
		meta = append(meta, map[string]any{
			"name": jobs[i].Name, "color": color, "emoji": emoji, "enabled": jobs[i].IsEnabled(),
		})
	}

	day := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, C().TZ)
	firstWeekday := (int(day.Weekday()) + 6) % 7
	var days []map[string]any
	for day.Month() == time.Month(month) {
		iso := day.Format("2006-01-02")
		paused := []string{}
		for i := range jobs {
			if jobs[i].pausedOn(iso) {
				paused = append(paused, jobs[i].Name)
			}
		}
		var projected []string
		if iso >= today {
			for i := range jobs {
				j := &jobs[i]
				if !j.IsEnabled() || !dayOk(j, day, hol, skips) {
					continue
				}
				if iso == today {
					t := RunAt(j, day)
					alreadyRan := false
					for _, rm := range ran[iso] {
						if rm.Job == j.Name {
							alreadyRan = true
						}
					}
					if alreadyRan || (!t.After(now) && now.After(t.Add(grace))) {
						continue // already ran today, or the slot was missed
					}
				}
				projected = append(projected, j.Name)
			}
		}
		marks := ran[iso]
		if marks == nil {
			marks = []runMark{}
		}
		if projected == nil {
			projected = []string{}
		}
		days = append(days, map[string]any{
			"date": iso, "weekday": (int(day.Weekday()) + 6) % 7,
			"holiday": names[iso], "skip": skips[iso], "paused": paused, "runs": marks, "projected": projected,
		})
		day = day.AddDate(0, 0, 1)
	}
	return map[string]any{
		"year": year, "month": month, "days": days, "first_weekday": firstWeekday, "jobs": meta,
	}
}

func validJobName(name string) bool {
	return name != "." && name != ".." && nameRe.MatchString(name)
}

func apiAddJob(body map[string]any) *apiError {
	j := Job{}
	getStr := func(k string) string { s, _ := body[k].(string); return s }
	j.Name = getStr("name")
	j.At = getStr("at")
	if j.At == "" {
		j.At = "09:00"
	}
	j.Days = getStr("days")
	if j.Days == "" {
		j.Days = "mon-fri"
	}
	j.Jitter = 120
	if v, ok := body["jitter"].(float64); ok {
		j.Jitter = int(v)
	}
	if v, ok := body["timeout"].(float64); ok {
		j.Timeout = int(v)
	}
	if v, ok := body["retries"].(float64); ok {
		j.Retries = int(v)
	}
	if v, ok := body["skip_holidays"].(bool); ok {
		j.SkipHolidays = &v
	}
	if v, ok := body["enabled"].(bool); ok {
		j.Enabled = &v
	}
	if v, ok := body["catch_up"].(bool); ok {
		j.CatchUp = v
	}
	j.Emoji = getStr("emoji")
	j.Color = getStr("color")
	if err := ValidVisual(j.Emoji, j.Color); err != nil {
		return eerr(400, "%v", err)
	}
	if v, ok := body["webhook"].(string); ok {
		j.Webhook = &v
	}
	if v, ok := body["env"].(map[string]any); ok {
		j.Env = map[string]string{}
		for k, e := range v {
			j.Env[k], _ = e.(string)
		}
	}
	if v, ok := body["docker"].(map[string]any); ok && v != nil {
		j.Docker = &DockerSpec{}
		j.Docker.Image, _ = v["image"].(string)
		j.Docker.Network, _ = v["network"].(string)
		j.Docker.Workdir, _ = v["workdir"].(string)
		if vv, ok := v["volumes"].([]any); ok {
			for _, s := range vv {
				if str, ok := s.(string); ok {
					j.Docker.Volumes = append(j.Docker.Volumes, str)
				}
			}
		}
		if ve, ok := v["env"].(map[string]any); ok {
			j.Docker.Env = map[string]string{}
			for k, e := range ve {
				j.Docker.Env[k], _ = e.(string)
			}
		}
	}
	if !validJobName(j.Name) {
		return eerr(400, "bad name %q (letters, digits, . _ -)", j.Name)
	}
	if _, _, err := ParseAt(j.At); err != nil {
		return eerr(400, "%v", err)
	}
	if _, err := ParseDays(j.Days); err != nil {
		return eerr(400, "%v", err)
	}
	if j.Jitter < 0 {
		return eerr(400, "jitter must be >= 0")
	}
	cmdStr := getStr("command")
	cmd, err := SplitQuoted(cmdStr)
	if err != nil {
		return eerr(400, "%v", err)
	}
	if len(cmd) == 0 {
		return eerr(400, "no command given")
	}
	j.Command = cmd
	fileMu.Lock()
	defer fileMu.Unlock()
	jobs, err := LoadJobs()
	if err != nil {
		return eerr(500, "%v", err)
	}
	for i := range jobs {
		if jobs[i].Name == j.Name {
			return eerr(409, "job %q exists", j.Name)
		}
	}
	if err := SaveJobs(append(jobs, j)); err != nil {
		return eerr(500, "%v", err)
	}
	return nil
}

func apiPatchJob(name string, body map[string]any) *apiError {
	fileMu.Lock()
	defer fileMu.Unlock()
	jobs, err := LoadJobs()
	if err != nil {
		return eerr(500, "%v", err)
	}
	idx := -1
	for i := range jobs {
		if jobs[i].Name == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return eerr(404, "no job %q", name)
	}
	j := &jobs[idx]
	for k, v := range body {
		switch k {
		case "date_pause":
			pause, _ := v.(map[string]any)
			date, _ := pause["date"].(string)
			paused, ok := pause["paused"].(bool)
			if _, err := time.Parse(time.DateOnly, date); err != nil || !ok {
				return eerr(400, "expected a valid date and a boolean paused value")
			}
			j.setPaused(date, paused)
		case "name":
			newName, _ := v.(string)
			if !validJobName(newName) {
				return eerr(400, "invalid job name")
			}
			for i := range jobs {
				if jobs[i].Name == newName && newName != name {
					return eerr(409, "job %q already exists", newName)
				}
			}
			j.Name = newName
		case "at":
			s, _ := v.(string)
			if _, _, err := ParseAt(s); err != nil {
				return eerr(400, "%v", err)
			}
			j.At = s
		case "days":
			s, _ := v.(string)
			if _, err := ParseDays(s); err != nil {
				return eerr(400, "%v", err)
			}
			j.Days = s
		case "jitter":
			f, _ := v.(float64)
			if f < 0 {
				return eerr(400, "jitter must be >= 0")
			}
			j.Jitter = int(f)
		case "timeout":
			f, _ := v.(float64)
			j.Timeout = int(f)
		case "retries":
			f, _ := v.(float64)
			if f < 0 {
				return eerr(400, "retries must be >= 0")
			}
			j.Retries = int(f)
		case "command":
			s, _ := v.(string)
			cmd, err := SplitQuoted(s)
			if err != nil {
				return eerr(400, "%v", err)
			}
			if len(cmd) == 0 {
				return eerr(400, "empty command")
			}
			j.Command = cmd
		case "skip_holidays", "enabled", "catch_up":
			b, _ := v.(bool)
			switch k {
			case "skip_holidays":
				j.SkipHolidays = &b
			case "enabled":
				j.Enabled = &b
			case "catch_up":
				j.CatchUp = b
			}
		case "webhook":
			if v == nil {
				j.Webhook = nil
			} else {
				s, _ := v.(string)
				j.Webhook = &s
			}
		case "env":
			if v == nil {
				j.Env = nil
				break
			}
			m, ok := v.(map[string]any)
			if !ok {
				return eerr(400, "env must be an object")
			}
			j.Env = map[string]string{}
			for ek, ev := range m {
				j.Env[ek], _ = ev.(string)
			}
		case "docker":
			if v == nil {
				j.Docker = nil
				break
			}
			m, ok := v.(map[string]any)
			if !ok {
				return eerr(400, "docker must be an object")
			}
			spec := DockerSpec{}
			spec.Image, _ = m["image"].(string)
			spec.Network, _ = m["network"].(string)
			spec.Workdir, _ = m["workdir"].(string)
			if vv, ok := m["volumes"].([]any); ok {
				for _, s := range vv {
					if str, ok := s.(string); ok {
						spec.Volumes = append(spec.Volumes, str)
					}
				}
			}
			if ve, ok := m["env"].(map[string]any); ok {
				spec.Env = map[string]string{}
				for k, e := range ve {
					spec.Env[k], _ = e.(string)
				}
			}
			j.Docker = &spec
		case "cwd":
			s, _ := v.(string)
			j.Cwd = s
		case "emoji":
			j.Emoji, _ = v.(string)
			if err := ValidVisual(j.Emoji, j.Color); err != nil {
				return eerr(400, "%v", err)
			}
		case "color":
			j.Color, _ = v.(string)
			if err := ValidVisual(j.Emoji, j.Color); err != nil {
				return eerr(400, "%v", err)
			}
		default:
			return eerr(400, "unknown field %q", k)
		}
	}
	if j.Name != name {
		if err := prepareRename(name, j.Name); err != nil {
			return err
		}
	}
	if err := SaveJobs(jobs); err != nil {
		return eerr(500, "%v", err)
	}
	return nil
}

// Called under fileMu after all patch fields have been validated.
// Keep history under its original name, including the last scheduled date.
// Publish the new state before the scheduler can see the renamed job.
func prepareRename(oldName, newName string) *apiError {
	if d := getDaemon(); d != nil && (d.hasRetry(oldName) || d.hasRetry(newName)) {
		return eerr(409, "wait for pending retries before renaming")
	}
	runs, err := LoadRuns()
	if err != nil {
		return eerr(500, "%v", err)
	}
	for _, run := range runs {
		if (run.Job == oldName || run.Job == newName) && run.Status == "running" {
			return eerr(409, "wait for the running job to finish before renaming")
		}
	}
	var state State
	if err := readJSON(StateFile, &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return eerr(500, "%v", err)
	}
	if entry, ok := state[oldName]; ok && entry.Date > state[newName].Date {
		state[newName] = entry
		if err := saveState(state); err != nil {
			return eerr(500, "%v", err)
		}
	}
	return nil
}

func apiRemoveJob(name string) error {
	fileMu.Lock()
	defer fileMu.Unlock()
	jobs, err := LoadJobs()
	if err != nil {
		return err
	}
	var rest []Job
	found := false
	for _, j := range jobs {
		if j.Name == name {
			found = true
			continue
		}
		rest = append(rest, j)
	}
	if !found {
		return fmt.Errorf("no job %q", name)
	}
	return SaveJobs(rest)
}

func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if getToken() != "" && r.URL.Path != "/" {
			got := r.Header.Get("Authorization")
			if got != "Bearer "+getToken() && r.URL.Query().Get("token") != getToken() {
				replyJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func serveCmd(host string, port int, noSchedule bool) {
	LoadConfig()
	setToken(os.Getenv("CRONRUN_TOKEN"))
	if !noSchedule {
		lock, err := acquireLock()
		if err != nil {
			fatal("%v", err)
		}
		defer lock.Close()
		daemonP.Store(NewDaemon())
	}
	mux := buildMux()
	srv := &http.Server{Addr: fmt.Sprintf("%s:%d", host, port), Handler: authMiddleware(mux)}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	mode := ""
	if noSchedule {
		mode = " — not scheduling"
	}
	say("web ui on http://%s:%d (tz %s, country %s)%s", host, port, C().TZ, C().Country, mode)
	if !noSchedule {
		go daemonP.Load().Run(ctx)
	}
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("%v", err)
		}
	case <-ctx.Done():
	}
	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shCtx)
	say("stopped")
}
