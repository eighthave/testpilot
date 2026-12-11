package main

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type config struct {
	Pool      string
	Size      int
	Labels    []string
	Run       string
	CPUs      int
	Memory    int64
	Boot      time.Duration
	Timeout   time.Duration
	Idle      time.Duration
	Retry     time.Duration
	LogDir    string
	LogSize   int64
	LogTotal  int64
	Retention time.Duration

	Host    string
	Backend string
	Image   string
	Env     []string // the settings files' variables, for the backend
}

type setting struct{ key, def, about string }

// settings lists every variable Testpilot reads. A setting without a default
// must be given, though the GITHUB_ ones only when GitHub is the service.
var settings = []setting{
	{"SERVICE", "github", "where jobs come from, github or a script"},
	{"GITHUB_TARGET", "", "organization, or owner/repo for a personal account"},
	{"GITHUB_APP_ID", "", "ID of the GitHub App"},
	{"GITHUB_INSTALLATION_ID", "", "ID of the App's installation"},
	{"GITHUB_APP_KEY", "", "path to the App's private key"},
	{"GITHUB_RUNNER_GROUP_ID", "1", "runner group that new runners join"},
	{"GITHUB_API", "https://api.github.com", "API address, for GitHub Enterprise Server"},
	{"GITHUB_SCALE_SET", "off", "on to get jobs through a runner scale set, which jobs then name in runs-on"},
	{"POOL", "", "name of this pool, used in runner names"},
	{"SIZE", "1", "number of runners to keep alive"},
	{"LABELS", "", "runner labels, separated by commas, with self-hosted, the host and the pool added"},
	{"RUN", "", "backend that boots one machine"},
	{"CPUS", "4", "cores each machine gets"},
	{"MEMORY", "8GB", "memory each machine gets"},
	{"BOOT_TIMEOUT", "10m", "longest a machine may take to start, 0 for no limit"},
	{"JOB_TIMEOUT", "6h", "longest a job may run"},
	{"IDLE_TIMEOUT", "0", "replace runners idle this long, 0 for never"},
	{"RETRY_DELAY", "30s", "pause after a runner fails, doubling up to ten minutes"},
	{"LOG_DIR", "logs", "folder for run logs, or off"},
	{"LOG_SIZE", "512MB", "longest one runner's log may get, 0 for no limit"},
	{"LOG_TOTAL", "10GB", "space for all run logs, where the oldest go first, 0 for no limit"},
	{"LOG_RETENTION", "30d", "delete run logs older than this, 0 to keep them"},
}

// renamed holds the settings whose names changed before 1.0.0, each with its
// new name. An old name would otherwise go to the backend unread, and the
// pool would quietly do without it. The list goes away with 1.0.0.
var renamed = map[string]string{"MEMORY_MB": "MEMORY", "RUNNER_TTL": "IDLE_TIMEOUT", "DISK": "IMAGE"}

// durations are the settings that take a length of time, each with an
// example. A bare number says nothing of its unit, so only 0 goes without one.
var durations = map[string]string{
	"BOOT_TIMEOUT": "10m", "JOB_TIMEOUT": "6h", "IDLE_TIMEOUT": "30m", "RETRY_DELAY": "30s", "LOG_RETENTION": "30d",
}

// poolName matches a name that is safe in a file's name and in a runner's.
var poolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

func load(vars map[string]string) (config, service, error) {
	e := env{vars: vars}
	cfg := e.config()
	svc := e.service(cfg)
	if e.errs != nil {
		e.fail("Run testpilot config to see every setting.")
	}
	return cfg, svc, errors.Join(e.errs...)
}

// config builds everything but the service.
func (e *env) config() config {
	vars := e.vars
	e.renames()
	cfg := config{
		Pool:      e.str("POOL"),
		Size:      e.num("SIZE"),
		Labels:    strings.FieldsFunc(e.str("LABELS"), func(r rune) bool { return r == ',' || r == ' ' }),
		Run:       e.str("RUN"),
		CPUs:      e.num("CPUS"),
		Memory:    e.size("MEMORY"),
		Boot:      e.dur("BOOT_TIMEOUT"),
		Timeout:   e.dur("JOB_TIMEOUT"),
		Idle:      e.dur("IDLE_TIMEOUT"),
		Retry:     e.dur("RETRY_DELAY"),
		LogDir:    e.str("LOG_DIR"),
		LogSize:   e.size("LOG_SIZE"),
		LogTotal:  e.size("LOG_TOTAL"),
		Retention: e.dur("LOG_RETENTION"),
		Host:      hostName(),
		Image:     vars["IMAGE"],
	}
	for k, v := range vars {
		if !secret(k) {
			cfg.Env = append(cfg.Env, k+"="+v)
		}
	}
	// Backends get the memory in MB, whatever the settings say.
	cfg.Env = append(cfg.Env, fmt.Sprint("CPUS=", cfg.CPUs), fmt.Sprint("MEMORY=", cfg.Memory>>20))
	// A runner carries only the labels it is given. Workflows ask for
	// self-hosted, and the host and pool names let a job pick one machine or
	// pool.
	has := func(l string) bool {
		return slices.ContainsFunc(cfg.Labels, func(x string) bool { return strings.EqualFold(x, l) })
	}
	if !has("self-hosted") {
		cfg.Labels = append([]string{"self-hosted"}, cfg.Labels...)
	}
	for _, l := range []string{cfg.Host, cfg.Pool} {
		if l != "" && !has(l) {
			cfg.Labels = append(cfg.Labels, l)
		}
	}
	cfg.Backend = filepath.Base(cfg.Run)

	if cfg.Pool != "" && !poolName.MatchString(cfg.Pool) {
		e.fail("POOL must be 1 to 32 letters, digits, hyphens or underscores")
	}
	if cfg.Size < 1 {
		e.fail("SIZE must be at least 1")
	}
	if cfg.CPUs < 1 {
		e.fail("CPUS must be at least 1")
	}
	if cfg.Memory < 64<<20 {
		e.fail("MEMORY must be at least 64MB")
	}
	if cfg.Timeout <= 0 {
		e.fail("JOB_TIMEOUT must be longer than zero")
	}
	if cfg.Retry <= 0 {
		e.fail("RETRY_DELAY must be longer than zero")
	}
	if cfg.Run != "" {
		if err := findProgram(cfg.Run); err != nil {
			e.fail("RUN cannot be started (%v)", err)
		}
	}
	if cfg.LogDir == "off" {
		cfg.LogDir = ""
	} else if err := os.MkdirAll(cfg.LogDir, 0o700); err != nil {
		e.fail("LOG_DIR cannot be created (%v)", err)
	}
	return cfg
}

// hostName is the name that starts each of this host's runners' names.
func hostName() string {
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(strings.ToLower(host), ".")
	return host
}

// logDir is where the pools that share these settings keep their logs.
func logDir(vars map[string]string) string { return cmp.Or(vars["LOG_DIR"], "logs") }

// service builds the service the settings choose, for a pool.
func (e *env) service(cfg config) service {
	path := e.str("SERVICE")
	if path != "github" {
		if err := findProgram(path); err != nil {
			e.fail("SERVICE cannot be started (%v)", err)
		}
		s := &script{path: path}
		for k, v := range e.vars {
			s.env = append(s.env, k+"="+v)
		}
		return s
	}
	gh := e.github()
	switch e.str("GITHUB_SCALE_SET") {
	case "on":
		return newScaleSet(gh, cfg)
	case "off":
	default:
		e.fail("GITHUB_SCALE_SET must be on or off")
	}
	return gh
}

// github builds GitHub from its settings.
func (e *env) github() *GitHub {
	gh := &GitHub{
		API:       strings.TrimRight(e.str("GITHUB_API"), "/"),
		Target:    e.str("GITHUB_TARGET"),
		AppID:     e.str("GITHUB_APP_ID"),
		InstallID: e.str("GITHUB_INSTALLATION_ID"),
		GroupID:   e.num("GITHUB_RUNNER_GROUP_ID"),
		HTTP:      &http.Client{Timeout: 30 * time.Second},
	}
	if path := e.str("GITHUB_APP_KEY"); path != "" {
		var err error
		if gh.Key, err = loadKey(path); err != nil {
			e.fail("GITHUB_APP_KEY cannot be read (%v)", err)
		}
	}
	return gh
}

// secret reports whether a setting is kept from backends and their jobs.
// That covers the service's own settings, and the ones for the GitHub App.
func secret(key string) bool {
	return strings.HasPrefix(key, "SERVICE_") ||
		strings.HasPrefix(key, "GITHUB_") && slices.ContainsFunc(settings, func(s setting) bool { return s.key == key })
}

// readFiles reads settings files, which hold lines of NAME=value. Blank lines
// and lines starting with # are skipped, quotes around a value are removed,
// and a later file overrides an earlier one. The files can also be loaded by
// a shell or by systemd.
func readFiles(paths []string) (map[string]string, error) {
	vars := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for n, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line[0] == '#' {
				continue
			}
			k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
			if !ok || !validName(k) {
				return nil, fmt.Errorf("%s:%d is not NAME=value", path, n+1)
			}
			v = strings.TrimSpace(v)
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				v = v[1 : len(v)-1]
			}
			vars[k] = v
		}
	}
	return vars, nil
}

func validName(k string) bool {
	for i, r := range k {
		if !(r == '_' || 'A' <= r && r <= 'Z' || 'a' <= r && r <= 'z' || i > 0 && '0' <= r && r <= '9') {
			return false
		}
	}
	return k != ""
}

// An env reads settings and collects every problem it finds, so that a bad
// configuration is reported all at once.
type env struct {
	vars map[string]string
	errs []error
}

// renames fails for each setting that is given by an old name.
func (e *env) renames() {
	for _, old := range slices.Sorted(maps.Keys(renamed)) {
		if _, ok := e.vars[old]; ok {
			e.fail("%s is now %s", old, renamed[old])
		}
	}
}

func (e *env) fail(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}

func (e *env) str(key string) string {
	var def string
	for _, s := range settings {
		if s.key == key {
			def = s.def
		}
	}
	v := cmp.Or(e.vars[key], def)
	if v == "" {
		e.fail("%s is not set", key)
	}
	return v
}

func (e *env) num(key string) int {
	n, err := strconv.Atoi(e.str(key))
	if err != nil {
		e.fail("%s must be a whole number", key)
	}
	return n
}

func (e *env) dur(key string) time.Duration {
	if !e.unit(key) {
		return 0
	}
	d, err := parseDuration(e.str(key))
	if err != nil {
		e.fail("%s %v", key, err)
	}
	return d
}

// unit reports whether a duration has a unit or is 0, and fails if not.
func (e *env) unit(key string) bool {
	n, err := strconv.Atoi(e.vars[key])
	if err == nil && n != 0 {
		e.fail("%s needs a unit, such as %s", key, durations[key])
	}
	return err != nil || n == 0
}

func (e *env) size(key string) int64 {
	n, err := parseSize(e.str(key))
	if err != nil {
		e.fail("%s must be a size such as 512MB", key)
	}
	return n
}

// parseSize accepts a number of bytes, or of KB, MB, GB or TB. The B can be
// left out.
func parseSize(s string) (int64, error) {
	s, unit := strings.TrimSuffix(strings.ToUpper(s), "B"), int64(1)
	if i := strings.IndexByte("KMGT", (s + " ")[max(0, len(s)-1)]); i >= 0 {
		s, unit = s[:len(s)-1], 1<<(10*(i+1))
	}
	n, err := strconv.ParseUint(s, 10, 40)
	return int64(n) * unit, err
}

// parseDuration accepts Go durations such as 90s or 1h30m, and a number of
// days written as 30d.
func parseDuration(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.ParseInt(days, 10, 64); err == nil {
			s = fmt.Sprint(n*24, "h")
		}
	}
	d, err := time.ParseDuration(s)
	if err == nil && d < 0 {
		err = errors.New("must not be negative")
	}
	return d, err
}
