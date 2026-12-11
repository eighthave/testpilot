package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// showWhy explains the last run that failed, or the one by the named runner.
func showWhy(args []string) error {
	name, files := splitName(args)
	vars, err := readFiles(files)
	if err != nil {
		return err
	}
	rec, err := findRun(vars, name, record.failed)
	if err != nil {
		return err
	}

	start, _ := time.Parse(stamp, rec.Time)
	took := (time.Duration(rec.TotalMS) * time.Millisecond).Round(time.Second)
	for _, l := range [][2]string{
		{"Job", strings.TrimSpace(rec.Repository + " " + rec.Job)},
		{"Result", cmp.Or(rec.Error, rec.Result)},
		{"Runner", rec.Runner},
		{"Started", start.Local().Format("Jan _2 15:04") + ", and took " + took.String()},
		{"Commit", strings.TrimSpace(rec.SHA + " " + rec.Ref)},
		{"Run", rec.RunURL},
	} {
		if l[1] != "" {
			fmt.Printf("%-9s%s\n", l[0], l[1])
		}
	}

	fmt.Println()
	for _, l := range jobLines(vars, rec, 30) {
		fmt.Println("  " + l)
	}
	if rec.Kept != "" {
		fmt.Printf("\nThe machine was kept. To look around in a copy of it, run\n  testpilot open %s %s\n", rec.Runner, cmp.Or(strings.Join(files, " "), "file..."))
	}
	return nil
}

// openKept starts a shell in a copy of the last machine that was kept, or of
// the named one.
func openKept(args []string) error {
	name, files := splitName(args)
	cfg, _, err := settingsFor("open", files)
	if err != nil {
		return err
	}
	rec, err := findRun(map[string]string{"LOG_DIR": cfg.LogDir, "POOL": cfg.Pool}, name, func(r record) bool { return r.Kept != "" })
	if err != nil {
		return err
	}
	// Ctrl-C is for whatever runs in the shell.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	cmd := command(context.Background(), cfg.Run, "open")
	// The slot after the pool's last is free to use while the pool runs.
	cmd.Env = backendEnv(cfg, rec.Runner, "", cfg.Size)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// splitName takes a runner's name off the front of a list of files.
func splitName(args []string) (name string, files []string) {
	if len(args) > 0 {
		if _, err := os.Stat(args[0]); err != nil && !strings.ContainsAny(args[0], `./\`) {
			return args[0], args[1:]
		}
	}
	return "", args
}

// findRun returns the newest run that fits, out of those by the named runner
// if there is a name, and by the pool if the settings have one. It reads the
// days from the newest back, and none older than the one that has the run.
func findRun(vars map[string]string, name string, fits func(record) bool) (record, error) {
	dir := logDir(vars)
	days, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return record{}, err
	}
	for _, day := range slices.Backward(days) {
		for _, r := range slices.Backward(dayRuns(dir, day.Name())) {
			if fits(r) && (name == "" || r.Runner == name) && (vars["POOL"] == "" || r.Pool == vars["POOL"]) {
				return r, nil
			}
		}
	}
	return record{}, fmt.Errorf("no such run is recorded in %s", dir)
}

// jobLines returns the last n lines of what a job printed, up to its error.
// GitHub has that. The run log only has what the runner itself printed, which
// is the next best. Neither is held whole, as a job may print without end.
func jobLines(vars map[string]string, rec record, n int) []string {
	if rec.RunID != "" && cmp.Or(vars["SERVICE"], "github") == "github" {
		e := env{vars: vars}
		gh := e.github()
		err := errors.Join(e.errs...)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			t := &tail{n: n, upTo: "##[error]"}
			if err = gh.JobLog(ctx, rec, t); err == nil {
				return t.last()
			}
		}
		slog.Warn("GitHub gave no log for this job, so this is the runner's own", "err", err)
	}
	t := &tail{n: n}
	f, err := os.Open(filepath.Join(logDir(vars), rec.Log))
	if err == nil {
		defer f.Close()
		// A line of a run log is at most the 1 MB that backend reads at a
		// time, and its time. So the last n begin within this much of its
		// end, and the one that the reading starts inside is left out.
		if _, err := f.Seek(-int64(n)*(1<<20+64), io.SeekEnd); err == nil {
			t.inside = true
		}
		_, err = io.Copy(t, f)
	}
	if err != nil {
		slog.Warn("the run log cannot be read", "err", err)
	}
	return t.last()
}

// lineMost is how much of one line testpilot why shows.
const lineMost = 400

// A tail keeps the last n lines of a log that is written to it, each cut at
// lineMost, and so holds little however long the log and its lines are. With
// upTo, they are the lines up to the last one that has it.
type tail struct {
	n      int
	upTo   string
	inside bool     // the log begins inside a line, which is not kept
	lines  [][]byte // the last n lines, the oldest first
	part   []byte   // the line that has not ended yet
	held   []string // the last n lines, as they were at the last one with upTo
}

func (t *tail) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		line, after, ended := bytes.Cut(rest, []byte("\n"))
		t.part = append(t.part, line[:min(len(line), lineMost-len(t.part))]...)
		if ended {
			t.end()
		}
		rest = after
	}
	return len(p), nil
}

// end takes the line that has just ended. It reuses the oldest line's room.
func (t *tail) end() {
	if t.inside {
		t.inside, t.part = false, t.part[:0]
		return
	}
	if len(t.lines) < t.n {
		t.lines = append(t.lines, nil)
	} else {
		oldest := t.lines[0]
		copy(t.lines, t.lines[1:])
		t.lines[t.n-1] = oldest
	}
	last := len(t.lines) - 1
	t.lines[last], t.part = t.part, t.lines[last][:0]
	if t.upTo != "" && bytes.Contains(t.lines[last], []byte(t.upTo)) {
		t.held = t.text()
	}
}

// when matches the time at the start of a log's line.
var when = regexp.MustCompile(`^\x{feff}?\d{4}-\d\d-\d\dT\S+ `)

// text returns the lines, without their times and safe to show.
func (t *tail) text() []string {
	lines := make([]string, len(t.lines))
	for i, l := range t.lines {
		lines[i] = printable(strings.ToValidUTF8(when.ReplaceAllString(string(l), ""), ""))
	}
	return lines
}

// last returns the lines that were kept, once the log has ended.
func (t *tail) last() []string {
	if len(t.part) > 0 {
		t.end()
	}
	if t.held != nil {
		return t.held
	}
	return t.text()
}
