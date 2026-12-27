package main

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	grace     = 15 * time.Minute
	logsKeep  = 100
	tickEvery = 30 * time.Second
)

type nowFn func() time.Time

var nowV atomic.Value

func Now() time.Time {
	if f, ok := nowV.Load().(nowFn); ok {
		return f()
	}
	return time.Now()
}

func SetNowFn(f nowFn) { nowV.Store(f) }

func RunAt(j *Job, day time.Time) time.Time {
	h, m, err := ParseAt(j.At)
	if err != nil {
		return time.Time{}
	}
	t := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, C().TZ)
	if j.Jitter > 0 {
		h1 := fnvMix(j.Name, day.Format("2006-01-02"))
		r := rand.New(rand.NewPCG(h1, h1^0x9E3779B97F4A7C15))
		t = t.Add(time.Duration(r.IntN(2*j.Jitter+1)-j.Jitter) * time.Second)
	}
	return t
}

func fnvMix(a, b string) uint64 {
	h := uint64(14695981039346656037)
	for _, s := range []string{a, "|", b} {
		for i := 0; i < len(s); i++ {
			h ^= uint64(s[i])
			h *= 1099511628211
		}
	}
	return h
}

func dayOk(j *Job, day time.Time, hol, skips map[string]bool) bool {
	days, err := ParseDays(j.Days)
	if err != nil {
		return false
	}
	iso := day.Format("2006-01-02")
	wd := (int(day.Weekday()) + 6) % 7
	return days[wd] && !skips[iso] && !j.pausedOn(iso) && !(j.SkipsHolidays() && hol[iso])
}

func NextRun(j *Job, from time.Time) *time.Time {
	skips := LoadSkips()
	hols := map[int]map[string]bool{}
	day := from
	for i := 0; i < 400; i++ {
		y := day.Year()
		if _, ok := hols[y]; !ok {
			hols[y] = HolidayDates(y)
		}
		if dayOk(j, day, hols[y], skips) {
			if t := RunAt(j, day); t.After(from) {
				return &t
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return nil
}

type child struct {
	id       string
	job      *Job
	start    time.Time
	logPath  string
	cmd      *exec.Cmd
	timedOut atomic.Bool
	manual   bool
	done     chan struct{}
}

type Daemon struct {
	mu       sync.Mutex
	children map[string]*child
	retryAt  map[string]time.Time
	first    bool
	// Exec starts a run; tests replace it with a recorder.
	Exec func(j *Job, trigger string, attempt int) error
}

func NewDaemon() *Daemon {
	d := &Daemon{children: map[string]*child{}, retryAt: map[string]time.Time{}, first: true}
	d.Exec = d.defaultExec
	return d
}

func (d *Daemon) defaultExec(j *Job, trigger string, attempt int) error {
	id, err := d.launch(j, trigger, attempt)
	if err != nil && id == "" {
		n := Now()
		e := RunEntry{
			ID: runID(j.Name, n), Job: j.Name,
			Start: n.In(C().TZ).Format(time.RFC3339), End: n.In(C().TZ).Format(time.RFC3339),
			Status: "fail", Trigger: trigger, Attempt: attempt, Error: err.Error(),
		}
		AppendRun(e)
		d.finishRun(j, trigger, attempt, e.Status, nil, err.Error(), n, n, "")
	}
	return err
}

func acquireLock() (*os.File, error) {
	f, err := os.OpenFile(LockFile, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another cronrun daemon is already running")
	}
	return f, nil
}

func (d *Daemon) Run(ctx context.Context) {
	d.Tick()
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			d.shutdown()
			return
		case <-t.C:
			func() {
				defer func() {
					if p := recover(); p != nil {
						warn("scheduler panic: %v", p)
					}
				}()
				d.Tick()
			}()
		}
	}
}

func (d *Daemon) shutdown() {
	d.mu.Lock()
	names := make([]string, 0, len(d.children))
	for n := range d.children {
		names = append(names, n)
	}
	d.mu.Unlock()
	for _, n := range names {
		d.signal(n, syscall.SIGTERM)
	}
}

func (d *Daemon) Tick() {
	LoadConfig()
	n := Now().In(C().TZ)
	jobs, err := LoadJobs()
	if err != nil {
		warn("bad %s: %v", JobsFile, err)
		return
	}
	state := loadState()
	skips := LoadSkips()
	hol := HolidayDates(n.Year())
	today := n.Format("2006-01-02")

	d.mu.Lock()
	wasFirst := d.first
	d.first = false
	d.mu.Unlock()
	if wasFirst {
		for i := range jobs {
			j := &jobs[i]
			if !j.IsEnabled() || !j.CatchUp || state[j.Name].Date == today || !dayOk(j, n, hol, skips) {
				continue
			}
			if RunAt(j, n).Before(n) {
				d.start(j, "catch_up", state, today)
			}
		}
	}
	for i := range jobs {
		j := &jobs[i]
		if !j.IsEnabled() {
			continue
		}
		if d.hasRetry(j.Name) {
			if d.popRetry(j.Name, n) && !skips[today] && !j.pausedOn(today) && state[j.Name].Attempts < j.Retries+1 {
				d.start(j, "retry", state, today)
			}
			continue
		}
		if state[j.Name].Date == today || !dayOk(j, n, hol, skips) {
			continue
		}
		t := RunAt(j, n)
		if t.After(n) || n.After(t.Add(grace)) {
			continue
		}
		d.start(j, "schedule", state, today)
	}
}

func (d *Daemon) hasRetry(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.retryAt[name]
	return ok
}

func (d *Daemon) popRetry(name string, n time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.retryAt[name]
	if ok && !n.Before(at) {
		delete(d.retryAt, name)
		return true
	}
	return false
}

func (d *Daemon) start(j *Job, trigger string, state State, today string) {
	if _, busy := d.children[j.Name]; busy {
		return
	}
	attempt := 0
	if trigger != "manual" {
		e := state[j.Name]
		e.Date, e.Attempts = today, e.Attempts+1
		state[j.Name] = e
		if err := saveState(state); err != nil {
			warn("save state: %v", err)
		}
		attempt = e.Attempts
	}
	d.Exec(j, trigger, attempt)
}

func (d *Daemon) launch(j *Job, trigger string, attempt int) (string, error) {
	argv, env, cwd, err := buildExec(j)
	if err != nil {
		return "", err
	}
	n := Now()
	id := runID(j.Name, n)
	f, logPath, err := createRunLog(j.Name, n, attempt)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(f, "--- %s %s %s\n", trigger, n.In(C().TZ).Format(time.RFC3339), strings.Join(argv, " "))

	c := &child{id: id, job: j, start: n, logPath: logPath, manual: trigger == "manual", done: make(chan struct{})}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = env, cwd, f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.cmd = cmd

	AppendRun(RunEntry{
		ID: id, Job: j.Name, Start: n.In(C().TZ).Format(time.RFC3339),
		Status: "running", Trigger: trigger, Attempt: attempt,
	})
	if err := cmd.Start(); err != nil {
		f.Close()
		end := Now().In(C().TZ).Format(time.RFC3339)
		UpdateRun(id, func(e *RunEntry) {
			e.End = end
			e.Status = "fail"
			e.Error = err.Error()
		})
		d.finishRun(j, trigger, attempt, "fail", nil, err.Error(), n, Now(), logPath)
		return id, err
	}
	UpdateRun(id, func(e *RunEntry) { e.Pid = cmd.Process.Pid })
	d.mu.Lock()
	d.children[j.Name] = c
	d.mu.Unlock()

	timeout := time.Duration(j.TimeoutSecs()) * time.Second
	time.AfterFunc(timeout, func() {
		c.timedOut.Store(true)
		d.signal(j.Name, syscall.SIGTERM)
	})
	time.AfterFunc(timeout+15*time.Second, func() { d.signal(j.Name, syscall.SIGKILL) })

	go func() {
		werr := cmd.Wait()
		code := -1
		if ps := cmd.ProcessState; ps != nil {
			code = ps.ExitCode()
		}
		status := "fail"
		if werr == nil {
			status = "ok"
		}
		if c.timedOut.Load() {
			status = "timeout"
		}
		end := Now()
		UpdateRun(id, func(e *RunEntry) {
			e.End = end.In(C().TZ).Format(time.RFC3339)
			e.Status = status
			ec := code
			e.ExitCode = &ec
			e.DurationS = end.Sub(c.start).Seconds()
		})
		appendRunLog(c, fmt.Sprintf("--- exit %d (%s)", code, status))
		f.Close()
		d.finishRun(c.job, trigger, attempt, status, &code, "", c.start, end, c.logPath)
		close(c.done)
	}()
	return id, nil
}

// finishRun schedules retries and notifies; a run is final when no retry
// follows (scheduled runs) or always (manual runs).
func (d *Daemon) finishRun(j *Job, trigger string, attempt int, status string, code *int, errMsg string, start, end time.Time, logPath string) {
	d.mu.Lock()
	delete(d.children, j.Name)
	retry := trigger != "manual" && status != "ok" && attempt <= j.Retries
	if retry {
		d.retryAt[j.Name] = end.Add(backoff(attempt))
	}
	d.mu.Unlock()
	if status != "ok" && (trigger == "manual" || !retry) {
		notifyFailure(j, status, code, start, end, logPath)
	}
}

func backoff(attempt int) time.Duration {
	m := 1 << attempt
	if m > 30 {
		m = 30
	}
	return time.Duration(m) * time.Minute
}

func (d *Daemon) signal(name string, sig syscall.Signal) {
	d.mu.Lock()
	c, ok := d.children[name]
	d.mu.Unlock()
	if !ok {
		return
	}
	syscall.Kill(-c.cmd.Process.Pid, sig)
}

func (d *Daemon) Running(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.children[name]
	return ok
}

func (d *Daemon) RunNow(j *Job) error {
	if d.Running(j.Name) {
		return fmt.Errorf("%s is already running", j.Name)
	}
	return d.Exec(j, "manual", 0)
}

// RunNowWait runs a job and blocks until it finishes (CLI use).
func (d *Daemon) RunNowWait(j *Job) error {
	if err := d.RunNow(j); err != nil {
		return err
	}
	d.mu.Lock()
	c := d.children[j.Name]
	d.mu.Unlock()
	if c != nil {
		<-c.done
	}
	return nil
}

func (d *Daemon) Kill(name string) error {
	if !d.Running(name) {
		return fmt.Errorf("%s is not running", name)
	}
	d.signal(name, syscall.SIGTERM)
	time.AfterFunc(10*time.Second, func() { d.signal(name, syscall.SIGKILL) })
	return nil
}

// KillByPID kills a job's running process from another process (CLI use) by
// reading the pid recorded in runs.json.
func KillByPID(name string) error {
	runs, err := LoadRuns()
	if err != nil {
		return err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Job == name && runs[i].Status == "running" {
			if runs[i].Pid <= 0 {
				return fmt.Errorf("%s has no recorded pid", name)
			}
			if err := syscall.Kill(-runs[i].Pid, syscall.SIGTERM); err != nil {
				return fmt.Errorf("kill %s: %w", name, err)
			}
			return nil
		}
	}
	return fmt.Errorf("%s is not running", name)
}

func runID(name string, t time.Time) string {
	return fmt.Sprintf("%s-%d", name, t.UnixNano())
}

func createRunLog(name string, t time.Time, attempt int) (*os.File, string, error) {
	dir := filepath.Join(LogDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	base := t.Format("20060102-150405")
	if attempt > 0 {
		base += fmt.Sprintf("-r%d", attempt)
	}
	path := filepath.Join(dir, base+".log")
	f, err := os.Create(path)
	if err != nil {
		return nil, "", err
	}
	pruneLogs(dir)
	return f, path, nil
}

func pruneLogs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fi struct {
		name string
		mod  time.Time
	}
	var files []fi
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			files = append(files, fi{e.Name(), info.ModTime()})
		}
	}
	for i := 0; i < len(files); i++ {
		for k := i + 1; k < len(files); k++ {
			if files[k].mod.Before(files[i].mod) {
				files[i], files[k] = files[k], files[i]
			}
		}
	}
	for i := 0; i < len(files)-logsKeep; i++ {
		_ = os.Remove(filepath.Join(dir, files[i].name))
	}
}

func appendRunLog(c *child, line string) {
	f, err := os.OpenFile(c.logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	fmt.Fprintln(f, line)
	f.Close()
}
