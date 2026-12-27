package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var notifyClient = &http.Client{Timeout: 10 * time.Second}

func buildExec(j *Job) (argv []string, env []string, cwd string, err error) {
	secrets, err := loadSecrets()
	if err != nil {
		return nil, nil, "", err
	}
	cwd = j.Cwd
	if cwd == "" {
		cwd, _ = os.UserHomeDir()
	}
	if j.Docker != nil {
		if j.Docker.Image == "" {
			return nil, nil, "", fmt.Errorf("docker job without image")
		}
		argv = dockerArgs(j, secrets)
		env = os.Environ()
	} else {
		if len(j.Command) == 0 {
			return nil, nil, "", fmt.Errorf("empty command")
		}
		for _, a := range j.Command {
			s, err := substitute(a, secrets)
			if err != nil {
				return nil, nil, "", err
			}
			argv = append(argv, s)
		}
		je, err := envList(j.Env, secrets)
		if err != nil {
			return nil, nil, "", err
		}
		env = append(os.Environ(), je...)
	}
	return argv, env, cwd, nil
}

func envList(m map[string]string, secrets map[string]string) ([]string, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		v, err := substitute(m[k], secrets)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		out = append(out, k+"="+v)
	}
	return out, nil
}

func dockerArgs(j *Job, secrets map[string]string) []string {
	name := fmt.Sprintf("cronrun-%s-%d", j.Name, time.Now().UnixNano())
	a := []string{"docker", "run", "--rm", "--name", name}
	for _, v := range j.Docker.Volumes {
		a = append(a, "-v", v)
	}
	if j.Docker.Network != "" {
		a = append(a, "--network", j.Docker.Network)
	}
	if j.Docker.Workdir != "" {
		a = append(a, "--workdir", j.Docker.Workdir)
	}
	keys := make([]string, 0, len(j.Docker.Env))
	for k := range j.Docker.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v, err := substitute(j.Docker.Env[k], secrets); err == nil {
			a = append(a, "-e", k+"="+v)
		} else {
			warn("docker env %s: %v", k, err)
		}
	}
	a = append(a, j.Docker.Image)
	for _, arg := range j.Command {
		if s, err := substitute(arg, secrets); err == nil {
			a = append(a, s)
		} else {
			warn("%v", err)
		}
	}
	return a
}

func webhookURL(j *Job) string {
	if j.Webhook != nil {
		return *j.Webhook
	}
	return C().NotifyWebhook
}

func notifyFailure(j *Job, status string, code *int, start, end time.Time, logPath string) {
	url := webhookURL(j)
	if url == "" {
		return
	}
	payload := map[string]any{
		"job":       j.Name,
		"status":    status,
		"exit_code": code,
		"start":     start.In(C().TZ).Format(time.RFC3339),
		"end":       end.In(C().TZ).Format(time.RFC3339),
		"log_tail":  tailFile(logPath, 2000),
	}
	b, _ := json.Marshal(payload)
	resp, err := notifyClient.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		warn("webhook for %s: %v", j.Name, err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		warn("webhook for %s: status %s", j.Name, resp.Status)
	}
}

func tailFile(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

func tailLogLines(name string, n int) ([]string, error) {
	dir := filepath.Join(LogDir, name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("no logs for %s", name)
	}
	var latest string
	var latestMod int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().UnixNano() >= latestMod {
			latestMod = info.ModTime().UnixNano()
			latest = filepath.Join(dir, e.Name())
		}
	}
	if latest == "" {
		return nil, fmt.Errorf("no logs for %s", name)
	}
	b, err := os.ReadFile(latest)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}
