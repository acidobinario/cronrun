package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	Dir          = envDir()
	ConfigFile   = filepath.Join(Dir, "config.json")
	JobsFile     = filepath.Join(Dir, "jobs.json")
	StateFile    = filepath.Join(Dir, "state.json")
	HolidaysFile = filepath.Join(Dir, "holidays.json")
	SkipFile     = filepath.Join(Dir, "skip.json")
	RunsFile     = filepath.Join(Dir, "runs.json")
	SecretsFile  = filepath.Join(Dir, "secrets.json")
	LockFile     = filepath.Join(Dir, "daemon.lock")
	LogDir       = filepath.Join(Dir, "logs")
)

// confState is an immutable snapshot of configuration, swapped atomically so
// the scheduler thread and HTTP handlers never race on it.
type confState struct {
	Country       string
	TZ            *time.Location
	NotifyWebhook string
}

var confP atomic.Pointer[confState]

func C() *confState {
	if c := confP.Load(); c != nil {
		return c
	}
	return &confState{TZ: time.UTC}
}

func envDir() string {
	if d := os.Getenv("CRONRUN_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".cronrun"
	}
	return filepath.Join(home, ".cronrun")
}

// fileMu serializes read-modify-write cycles on state files across the
// daemon's goroutines and HTTP handlers.
var fileMu sync.Mutex

type Config struct {
	Country       string `json:"country"`
	TZ            string `json:"tz"`
	NotifyWebhook string `json:"notify_webhook,omitempty"`
}

func LoadConfig() {
	var cfg Config
	if err := readJSON(ConfigFile, &cfg); err != nil && !errors.Is(err, os.ErrNotExist) {
		warn("bad %s: %v", ConfigFile, err)
	}
	changed := false
	if cfg.Country == "" {
		cfg.Country, changed = detectCountry()
		if cfg.Country == "" {
			warnOnce("no-country", "country not detected; holidays won't be skipped (cronrun config --country XX)")
		} else {
			say("detected country %s", cfg.Country)
		}
	}
	if cfg.TZ == "" {
		cfg.TZ = detectTZ()
		changed = true
		say("detected timezone %s", cfg.TZ)
	}
	if changed {
		writeJSON(ConfigFile, cfg, 0o644)
	}
	if c := os.Getenv("CRONRUN_COUNTRY"); c != "" {
		cfg.Country = strings.ToUpper(c)
	}
	if t := os.Getenv("CRONRUN_TZ"); t != "" {
		cfg.TZ = t
	}
	loc, err := time.LoadLocation(cfg.TZ)
	if err != nil {
		warn("bad tz %q, using UTC", cfg.TZ)
		loc = time.UTC
	}
	confP.Store(&confState{Country: cfg.Country, TZ: loc, NotifyWebhook: cfg.NotifyWebhook})
}

func detectTZ() string {
	if b, err := os.ReadFile("/etc/timezone"); err == nil {
		if tz := strings.TrimSpace(string(b)); tz != "" {
			if _, err := time.LoadLocation(tz); err == nil {
				return tz
			}
		}
	}
	if link, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		for _, prefix := range []string{"/usr/share/zoneinfo/", "/usr/lib/zoneinfo/"} {
			if rest, ok := strings.CutPrefix(link, prefix); ok && rest != "" {
				return rest
			}
		}
	}
	return "UTC"
}

var localeRe = regexp.MustCompile(`^[a-z]{2}_([A-Za-z]{2})(?:\.|$)`)

func detectCountry() (string, bool) {
	for _, v := range []string{"LC_ALL", "LC_TIME", "LANG"} {
		if m := localeRe.FindStringSubmatch(os.Getenv(v)); m != nil {
			return strings.ToUpper(m[1]), true
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://ip-api.com/json/?fields=countryCode")
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var out struct {
		CountryCode string `json:"countryCode"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) == nil && len(out.CountryCode) == 2 {
		return strings.ToUpper(out.CountryCode), true
	}
	return "", false
}

var DayNames = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

func ParseDays(spec string) (map[int]bool, error) {
	out := map[int]bool{}
	if spec == "all" {
		for i := range DayNames {
			out[i] = true
		}
		return out, nil
	}
	for _, part := range strings.Split(spec, ",") {
		if a, b, ok := strings.Cut(part, "-"); ok {
			ai, bi := dayIdx(a), dayIdx(b)
			if ai < 0 || bi < 0 {
				return nil, fmt.Errorf("unknown day in %q (use mon..sun, mon-fri or all)", spec)
			}
			if ai > bi {
				ai, bi = bi, ai
			}
			for i := ai; i <= bi; i++ {
				out[i] = true
			}
		} else {
			i := dayIdx(part)
			if i < 0 {
				return nil, fmt.Errorf("unknown day %q (use mon..sun, mon-fri or all)", part)
			}
			out[i] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no valid days in %q", spec)
	}
	return out, nil
}

func dayIdx(s string) int {
	for i, d := range DayNames {
		if s == d {
			return i
		}
	}
	return -1
}

func ParseAt(s string) (int, int, error) {
	h, m, _ := strings.Cut(s, ":")
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, fmt.Errorf("bad time %q (use HH:MM, 24h)", s)
	}
	return hh, mm, nil
}

type DockerSpec struct {
	Image   string            `json:"image"`
	Volumes []string          `json:"volumes,omitempty"`
	Network string            `json:"network,omitempty"`
	Workdir string            `json:"workdir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type Job struct {
	Name         string            `json:"name"`
	At           string            `json:"at"`
	Jitter       int               `json:"jitter"`
	Days         string            `json:"days"`
	SkipDates    []string          `json:"skip_dates,omitempty"`
	SkipHolidays *bool             `json:"skip_holidays"`
	Enabled      *bool             `json:"enabled"`
	Command      []string          `json:"command"`
	Env          map[string]string `json:"env,omitempty"`
	Cwd          string            `json:"cwd,omitempty"`
	Timeout      int               `json:"timeout,omitempty"`
	Retries      int               `json:"retries,omitempty"`
	Docker       *DockerSpec       `json:"docker,omitempty"`
	Webhook      *string           `json:"webhook,omitempty"`
	CatchUp      bool              `json:"catch_up,omitempty"`
	Emoji        string            `json:"emoji,omitempty"`
	Color        string            `json:"color,omitempty"`
}

func (j *Job) pausedOn(date string) bool { return slices.Contains(j.SkipDates, date) }

func (j *Job) setPaused(date string, paused bool) {
	if paused {
		if !j.pausedOn(date) {
			j.SkipDates = append(j.SkipDates, date)
			slices.Sort(j.SkipDates)
		}
	} else {
		j.SkipDates = slices.DeleteFunc(j.SkipDates, func(d string) bool { return d == date })
	}
}

func (j *Job) IsEnabled() bool     { return j.Enabled == nil || *j.Enabled }
func (j *Job) SkipsHolidays() bool { return j.SkipHolidays == nil || *j.SkipHolidays }
func (j *Job) TimeoutSecs() int {
	if j.Timeout > 0 {
		return j.Timeout
	}
	return 3600
}

// Stable per-job visuals for the calendar, derived from the name.
var (
	jobPalette = []string{"#4da3ff", "#3ecf8e", "#f0a13c", "#ff6b6b", "#b07cff",
		"#2dd4bf", "#f472b6", "#a3e635", "#fb923c", "#60a5fa"}
	jobEmoji = []string{"⏰", "🌙", "🚀", "☕", "📦", "🔧", "📧", "🧪", "🗄️", "⚡"}
)

// Visual returns the job's calendar visuals: explicit overrides when set,
// otherwise a stable hash-derived pick from the palette.
func (j *Job) Visual() (color, emoji string) {
	defC, defE := func() (string, string) {
		r := rand.New(rand.NewPCG(fnvMix(j.Name, "color"), fnvMix(j.Name, "emoji")))
		return jobPalette[r.IntN(len(jobPalette))], jobEmoji[r.IntN(len(jobEmoji))]
	}()
	color, emoji = j.Color, j.Emoji
	if color == "" {
		color = defC
	}
	if emoji == "" {
		emoji = defE
	}
	return color, emoji
}

var colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{3,8}$`)

func ValidVisual(emoji, color string) error {
	if len([]rune(emoji)) > 8 {
		return fmt.Errorf("emoji too long (max 8 characters)")
	}
	if color != "" && !colorRe.MatchString(color) {
		return fmt.Errorf("bad color %q (use #RGB or #RRGGBB)", color)
	}
	return nil
}

type jobsFile struct {
	Jobs []Job `json:"jobs"`
}

func LoadJobs() ([]Job, error) {
	var wrap jobsFile
	if err := readJSON(JobsFile, &wrap); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return wrap.Jobs, nil
}

func SaveJobs(jobs []Job) error {
	return writeJSON(JobsFile, jobsFile{jobs}, 0o644)
}

func FindJob(name string) (*Job, error) {
	jobs, err := LoadJobs()
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		if jobs[i].Name == name {
			return &jobs[i], nil
		}
	}
	return nil, fmt.Errorf("no job %q", name)
}

type StateEntry struct {
	Date     string `json:"date"`
	Attempts int    `json:"attempts"`
}

type State map[string]StateEntry

func (s *State) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*s = State{}
	for k, v := range raw {
		if len(v) > 0 && v[0] == '"' {
			var d string
			if err := json.Unmarshal(v, &d); err != nil {
				return fmt.Errorf("state %q: %w", k, err)
			}
			(*s)[k] = StateEntry{Date: d}
			continue
		}
		var e StateEntry
		if err := json.Unmarshal(v, &e); err != nil {
			return fmt.Errorf("state %q: %w", k, err)
		}
		(*s)[k] = e
	}
	return nil
}

func loadState() State {
	var s State
	if err := readJSON(StateFile, &s); err != nil && !errors.Is(err, os.ErrNotExist) {
		warn("bad %s: %v", StateFile, err)
	}
	if s == nil {
		s = State{}
	}
	return s
}

func saveState(s State) error { return writeJSON(StateFile, s, 0o644) }

func LoadSkips() map[string]bool {
	var list []string
	if err := readJSON(SkipFile, &list); err != nil && !errors.Is(err, os.ErrNotExist) {
		warn("bad %s: %v", SkipFile, err)
	}
	out := map[string]bool{}
	for _, d := range list {
		out[d] = true
	}
	return out
}

func SaveSkips(list []string) error {
	sortStrings(list)
	return writeJSON(SkipFile, list, 0o644)
}

type RunEntry struct {
	ID        string  `json:"id"`
	Job       string  `json:"job"`
	Start     string  `json:"start"`
	End       string  `json:"end,omitempty"`
	ExitCode  *int    `json:"exit_code,omitempty"`
	DurationS float64 `json:"duration_s,omitempty"`
	Status    string  `json:"status"`
	Trigger   string  `json:"trigger,omitempty"`
	Attempt   int     `json:"attempt,omitempty"`
	Pid       int     `json:"pid,omitempty"`
	Error     string  `json:"error,omitempty"`
	// Ts carries the legacy python field so old entries render in the UI.
	Ts string `json:"ts,omitempty"`
}

func LoadRuns() ([]RunEntry, error) {
	var runs []RunEntry
	if err := readJSON(RunsFile, &runs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return runs, nil
}

const runsMax = 1000

func AppendRun(e RunEntry) {
	fileMu.Lock()
	defer fileMu.Unlock()
	runs, err := LoadRuns()
	if err != nil {
		warn("bad %s: %v", RunsFile, err)
		runs = nil
	}
	runs = append(runs, e)
	if len(runs) > runsMax {
		runs = runs[len(runs)-runsMax:]
	}
	writeJSON(RunsFile, runs, 0o644)
}

func UpdateRun(id string, mut func(*RunEntry)) {
	fileMu.Lock()
	defer fileMu.Unlock()
	runs, err := LoadRuns()
	if err != nil {
		return
	}
	for i := range runs {
		if runs[i].ID == id {
			mut(&runs[i])
			writeJSON(RunsFile, runs, 0o644)
			return
		}
	}
}

func loadSecrets() (map[string]string, error) {
	var m map[string]string
	if err := readJSON(SecretsFile, &m); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	return m, nil
}

func SaveSecrets(m map[string]string) error {
	return writeJSON(SecretsFile, m, 0o600)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(path string, v any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func SplitQuoted(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var inWord, inS, inD bool
	for _, r := range s {
		switch {
		case inS:
			if r == '\'' {
				inS = false
			} else {
				cur.WriteRune(r)
			}
		case inD:
			if r == '"' {
				inD = false
			} else {
				cur.WriteRune(r)
			}
		case r == '\'':
			inS, inWord = true, true
		case r == '"':
			inD, inWord = true, true
		case r == ' ' || r == '\t':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inS || inD {
		return nil, fmt.Errorf("unterminated quote")
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out, nil
}

var secretRe = regexp.MustCompile(`\$\{SECRET\.([A-Za-z0-9_]+)\}`)

func substitute(s string, secrets map[string]string) (string, error) {
	var missing []string
	out := secretRe.ReplaceAllStringFunc(s, func(m string) string {
		name := secretRe.FindStringSubmatch(m)[1]
		if v, ok := secrets[name]; ok {
			return v
		}
		missing = append(missing, name)
		return m
	})
	if missing != nil {
		return "", fmt.Errorf("unknown secret(s): %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func sortStrings(s []string) { slices.Sort(s) }

func say(f string, a ...any)  { fmt.Printf("cronrun: "+f+"\n", a...) }
func warn(f string, a ...any) { fmt.Fprintf(os.Stderr, "cronrun: warning: "+f+"\n", a...) }
func fatal(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "cronrun: "+f+"\n", a...)
	os.Exit(1)
}

var (
	warned   = map[string]bool{}
	warnedMu sync.Mutex
)

func warnOnce(key, f string, a ...any) {
	warnedMu.Lock()
	defer warnedMu.Unlock()
	if !warned[key] {
		warned[key] = true
		warn(f, a...)
	}
}
