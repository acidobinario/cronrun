package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var nameFlagRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(s string) error {
	*l = append(*l, s)
	return nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, rest := os.Args[1], os.Args[2:]
	tail := []string{}
	if i := indexOf(rest, "--"); i >= 0 {
		tail, rest = rest[i+1:], rest[:i]
	}
	switch cmd {
	case "add":
		// the job name must come first: Go's flag pkg stops at positionals
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			usage()
		}
		cmdAdd(rest[1:], tail, rest[0])
	case "rm":
		cmdRm(rest)
	case "on", "off":
		cmdToggle(cmd, rest)
	case "skip", "unskip":
		cmdSkip(cmd, rest)
	case "list":
		cmdList()
	case "next":
		cmdNext()
	case "holidays":
		cmdHolidays(rest)
	case "config":
		cmdConfig(rest)
	case "logs":
		cmdLogs(rest)
	case "runnow":
		cmdRunNow(rest)
	case "kill":
		cmdKill(rest)
	case "run":
		cmdRun(rest)
	case "serve":
		cmdServe(rest)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: cronrun <command>

  add NAME --at 09:00 [opts] -- CMD ARGS
      opts: --jitter SEC (± random, default 120) --days mon-fri|mon,wed|all
            --timeout SEC --retries N --env K=V --cwd DIR
            --webhook URL|none --catch-up --no-skip-holidays
            --docker-image IMG --docker-volume HOST:CT --docker-net NET
            --docker-workdir DIR --docker-env K=V
  rm NAME | on NAME | off NAME
  skip DATE | unskip DATE          pause/resume all jobs on a day (YYYY-MM-DD)
  list | next | logs NAME [-n N] | holidays [YEAR]
  config [--country CC] [--tz ZONE] [--webhook URL|none]
  runnow NAME | kill NAME
  run [--once]                     daemon (scheduler only)
  serve [--host H] [--port P] [--no-schedule]   web UI + scheduler
`)
	os.Exit(2)
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

func cmdAdd(args []string, tail []string, name string) {
	fs := flag.NewFlagSet("add", flag.ExitOnError)
	at := fs.String("at", "", "HH:MM 24h, local time (required)")
	jitter := fs.Int("jitter", 120, "random ± seconds per run")
	days := fs.String("days", "mon-fri", "mon-fri, mon,wed,fri or all")
	timeout := fs.Int("timeout", 0, "kill after SEC (default 3600)")
	retries := fs.Int("retries", 0, "retry failed runs N times")
	cwd := fs.String("cwd", "", "working directory (default home)")
	webhook := fs.String("webhook", "", "webhook URL on failure, or 'none'")
	noSkipHol := fs.Bool("no-skip-holidays", false, "run on holidays too")
	catchUp := fs.Bool("catch-up", false, "run once on daemon start if today's slot was missed")
	emoji := fs.String("emoji", "", "calendar emoji for this job (default: derived)")
	vcolor := fs.String("color", "", "calendar color, #RRGGBB (default: derived)")
	var envs, dVols, dEnvs listFlag
	fs.Var(&envs, "env", "environment variable K=V (repeatable)")
	img := fs.String("docker-image", "", "run the job in this docker image")
	fs.Var(&dVols, "docker-volume", "docker volume HOST:CT (repeatable)")
	dNet := fs.String("docker-net", "", "docker network")
	dWd := fs.String("docker-workdir", "", "docker workdir")
	fs.Var(&dEnvs, "docker-env", "docker env K=V (repeatable)")
	fs.Parse(args)
	if *at == "" || len(tail) == 0 {
		fatal("usage: cronrun add NAME --at HH:MM [opts] -- CMD ARGS")
	}
	if !nameFlagRe.MatchString(name) {
		fatal("bad name %q (letters, digits, . _ -)", name)
	}
	if _, _, err := ParseAt(*at); err != nil {
		fatal("%v", err)
	}
	if _, err := ParseDays(*days); err != nil {
		fatal("%v", err)
	}
	if *jitter < 0 || *retries < 0 || *timeout < 0 {
		fatal("jitter/retries/timeout must be >= 0")
	}
	j := Job{
		Name: name, At: *at, Jitter: *jitter, Days: *days,
		SkipHolidays: boolPtr(!*noSkipHol), Enabled: boolPtr(true),
		Command: tail, Cwd: *cwd, Timeout: *timeout, Retries: *retries,
		CatchUp: *catchUp,
	}
	if len(envs) > 0 {
		j.Env = map[string]string{}
		for _, e := range envs {
			k, v, ok := strings.Cut(e, "=")
			if !ok || k == "" {
				fatal("bad --env %q (K=V)", e)
			}
			j.Env[k] = v
		}
	}
	if *img != "" {
		j.Docker = &DockerSpec{Image: *img, Volumes: dVols, Network: *dNet, Workdir: *dWd}
		if len(dEnvs) > 0 {
			j.Docker.Env = map[string]string{}
			for _, e := range dEnvs {
				k, v, ok := strings.Cut(e, "=")
				if !ok || k == "" {
					fatal("bad --docker-env %q (K=V)", e)
				}
				j.Docker.Env[k] = v
			}
		}
	}
	if *webhook != "" {
		j.Webhook = webhookPtr(*webhook)
	}
	j.Emoji, j.Color = *emoji, *vcolor
	if err := ValidVisual(j.Emoji, j.Color); err != nil {
		fatal("%v", err)
	}
	LoadConfig()
	fileMu.Lock()
	jobs, err := LoadJobs()
	if err != nil {
		fatal("%v", err)
	}
	for i := range jobs {
		if jobs[i].Name == name {
			fatal("job %q exists", name)
		}
	}
	if err := SaveJobs(append(jobs, j)); err != nil {
		fatal("%v", err)
	}
	fileMu.Unlock()
	say("added %s: %s ±%ds %s -> %s", name, *at, *jitter, *days, strings.Join(tail, " "))
}

func cmdRm(args []string) {
	if len(args) != 1 {
		fatal("usage: cronrun rm NAME")
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	jobs, err := LoadJobs()
	if err != nil {
		fatal("%v", err)
	}
	var rest []Job
	found := false
	for _, j := range jobs {
		if j.Name == args[0] {
			found = true
			continue
		}
		rest = append(rest, j)
	}
	if !found {
		fatal("no job %q", args[0])
	}
	if err := SaveJobs(rest); err != nil {
		fatal("%v", err)
	}
	say("removed %s", args[0])
}

func cmdToggle(onOff string, args []string) {
	if len(args) != 1 {
		fatal("usage: cronrun %s NAME", onOff)
	}
	fileMu.Lock()
	defer fileMu.Unlock()
	jobs, err := LoadJobs()
	if err != nil {
		fatal("%v", err)
	}
	enabled := onOff == "on"
	found := false
	for i := range jobs {
		if jobs[i].Name == args[0] {
			jobs[i].Enabled = &enabled
			found = true
		}
	}
	if !found {
		fatal("no job %q", args[0])
	}
	if err := SaveJobs(jobs); err != nil {
		fatal("%v", err)
	}
	say("%s %s", args[0], onOff)
}

func cmdSkip(addSkip string, args []string) {
	if len(args) != 1 {
		fatal("usage: cronrun %s YYYY-MM-DD", addSkip)
	}
	d, err := time.Parse("2006-01-02", args[0])
	if err != nil {
		fatal("bad date %q (YYYY-MM-DD)", args[0])
	}
	iso := d.Format("2006-01-02")
	skips := LoadSkips()
	if addSkip == "skip" {
		skips[iso] = true
	} else {
		delete(skips, iso)
	}
	list := make([]string, 0, len(skips))
	for k := range skips {
		list = append(list, k)
	}
	if err := SaveSkips(list); err != nil {
		fatal("%v", err)
	}
	verb := "unskip"
	if addSkip == "skip" {
		verb = "skip"
	}
	say("%s %s (jobs won't run that day)", verb, iso)
}

func cmdList() {
	LoadConfig()
	jobs, err := LoadJobs()
	if err != nil {
		fatal("%v", err)
	}
	if len(jobs) == 0 {
		say("no jobs (cronrun add ...)")
		return
	}
	state := loadState()
	for i := range jobs {
		j := &jobs[i]
		flag := "on "
		if !j.IsEnabled() {
			flag = "off"
		}
		sched := fmt.Sprintf("%s ±%ds %s", j.At, j.Jitter, j.Days)
		if j.SkipsHolidays() {
			sched += " nohol"
		}
		extra := ""
		if j.Docker != nil {
			extra = fmt.Sprintf("docker:%s ", j.Docker.Image)
		}
		say("%-16s %s  %-30s %-28s %s last: %s", j.Name, flag, sched, extra+strings.Join(j.Command, " "), triggerInfo(j), state[j.Name].Date)
	}
	if skips := sortedKeys(LoadSkips()); len(skips) > 0 {
		say("skip days:      %s", strings.Join(skips, ", "))
	}
}

func triggerInfo(j *Job) string {
	if j.Retries > 0 {
		return fmt.Sprintf("[retries=%d]", j.Retries)
	}
	return ""
}

func cmdNext() {
	LoadConfig()
	jobs, err := LoadJobs()
	if err != nil {
		fatal("%v", err)
	}
	n := time.Now().In(C().TZ)
	for i := range jobs {
		j := &jobs[i]
		if !j.IsEnabled() {
			say("%-16s (off)", j.Name)
			continue
		}
		if t := NextRun(j, n); t != nil {
			say("%-16s %s", j.Name, t.Format(time.RFC3339))
		} else {
			say("%-16s never (check --days)", j.Name)
		}
	}
}

func cmdHolidays(args []string) {
	LoadConfig()
	year := time.Now().In(C().TZ).Year()
	if len(args) == 1 {
		var err error
		year, err = strconv.Atoi(args[0])
		if err != nil {
			fatal("bad year %q", args[0])
		}
	}
	dates := HolidayDates(year)
	if len(dates) == 0 {
		fatal("no holidays known for %s %d", C().Country, year)
	}
	names := HolidayNames(year)
	for _, d := range sortedKeys(dates) {
		if names[d] != "" {
			say("%s  %s", d, names[d])
		} else {
			say("%s", d)
		}
	}
}

func cmdConfig(args []string) {
	fs := flag.NewFlagSet("config", flag.ExitOnError)
	country := fs.String("country", "", "2-letter ISO country code")
	tz := fs.String("tz", "", "IANA timezone, e.g. America/Santiago")
	webhook := fs.String("webhook", "", "failure webhook URL, or 'none' to clear")
	fs.Parse(args)
	LoadConfig()
	if *country == "" && *tz == "" && *webhook == "" {
		say("country: %s\ntz:      %s\nwebhook: %s", C().Country, C().TZ.String(), C().NotifyWebhook)
		return
	}
	var cfg Config
	if err := readJSON(ConfigFile, &cfg); err != nil {
		cfg = Config{Country: C().Country, TZ: C().TZ.String(), NotifyWebhook: C().NotifyWebhook}
	}
	if *country != "" {
		if !regexp.MustCompile(`^[A-Za-z]{2}$`).MatchString(*country) {
			fatal("country must be a 2-letter ISO code, e.g. CL")
		}
		cfg.Country = strings.ToUpper(*country)
	}
	if *tz != "" {
		if _, err := time.LoadLocation(*tz); err != nil {
			fatal("unknown timezone %q (e.g. America/Santiago)", *tz)
		}
		cfg.TZ = *tz
	}
	if *webhook != "" {
		if *webhook == "none" {
			cfg.NotifyWebhook = ""
		} else {
			cfg.NotifyWebhook = *webhook
		}
	}
	if err := writeJSON(ConfigFile, cfg, 0o644); err != nil {
		fatal("%v", err)
	}
	LoadConfig()
	say("country=%s tz=%s webhook=%s (applies within ~30s)", C().Country, C().TZ, C().NotifyWebhook)
}

func cmdLogs(args []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	n := fs.Int("n", 50, "lines to show")
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fatal("usage: cronrun logs NAME [-n N]")
	}
	fs.Parse(args[1:])
	if fs.NArg() != 0 {
		fatal("usage: cronrun logs NAME [-n N]")
	}
	lines, err := tailLogLines(args[0], *n)
	if err != nil {
		fatal("%v", err)
	}
	for _, l := range lines {
		fmt.Println(l)
	}
}

func cmdRunNow(args []string) {
	if len(args) != 1 {
		fatal("usage: cronrun runnow NAME")
	}
	LoadConfig()
	j, err := FindJob(args[0])
	if err != nil {
		fatal("%v", err)
	}
	lock, err := acquireLock()
	if err != nil {
		fatal("%v", err)
	}
	d := NewDaemon()
	if err := d.RunNowWait(j); err != nil {
		lock.Close()
		fatal("%v", err)
	}
	lock.Close()
	say("%s finished (see cronrun logs %s)", j.Name, j.Name)
}

func cmdKill(args []string) {
	if len(args) != 1 {
		fatal("usage: cronrun kill NAME")
	}
	LoadConfig()
	if err := KillByPID(args[0]); err != nil {
		fatal("%v", err)
	}
	say("sent SIGTERM to %s", args[0])
}

func cmdRun(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	once := fs.Bool("once", false, "one check, then exit")
	fs.Parse(args)
	LoadConfig()
	if *once {
		NewDaemon().Tick()
		return
	}
	lock, err := acquireLock()
	if err != nil {
		fatal("%v", err)
	}
	defer lock.Close()
	say("daemon on %s, country %s; jobs: %s", C().TZ, C().Country, JobsFile)
	cmdNext()
	d := NewDaemon()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d.Run(ctx)
	say("stopped")
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("host", "127.0.0.1", "listen host")
	port := fs.Int("port", 8080, "listen port")
	noSchedule := fs.Bool("no-schedule", false, "serve UI only; cronrun run fires the jobs")
	fs.Parse(args)
	serveCmd(*host, *port, *noSchedule)
}

func boolPtr(b bool) *bool        { return &b }
func webhookPtr(s string) *string { return &s }
