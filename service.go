package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A service is where jobs come from. GitHub is built in, and a script can
// stand in for any other.
type service interface {
	// Start registers a runner that is good for one job.
	Start(ctx context.Context, name string, labels []string) (runner, error)
	// Stop removes a runner, and must fail if it is running a job. A runner
	// that is already gone is not an error.
	Stop(ctx context.Context, r runner) error
	// Check proves the service can be reached, and says what it found.
	Check(ctx context.Context) (string, error)
}

// A service may do more than those three things, and says so by having one
// of the methods below. Nothing asks which service it is.

// A dropper is a service that fails a job when none of the pool's runners is
// online, where the others keep it waiting.
type dropper interface {
	// Drops reports whether it does. The pool then never lets its last
	// online runner go before another is online.
	Drops(ctx context.Context) bool
	// Pause keeps new jobs from a runner, which goes on with the one it
	// has. The pool asks for it before the runner's machine may go, as a
	// runner that the service still takes for online could be given a job
	// that nothing will ever run.
	Pause(ctx context.Context, r runner) error
}

// errLone is what a pool of one gets from a service that drops jobs.
var errLone = errors.New("SIZE must be at least 2 with this service. It fails a job when none of the pool's runners is online, so one machine has to stay online while another is replaced.")

// leaveLine is what a machine prints when its job's own work is over, if it
// then keeps its runner online until its standard input ends.
const leaveLine = "::testpilot:: LEAVING"

// A listener is a service that is told of its jobs, and has to be heard out
// for as long as the pool runs.
type listener interface {
	// Listen hears of jobs until ctx is done. room tells it how many jobs
	// the pool can have at once right now, and whether it takes any more.
	Listen(ctx context.Context, room func() (jobs int, more bool))
}

// A witness is a service that knows more of a job than its machine printed.
type witness interface {
	// Heard adds what the service knows of a runner's job to its record,
	// once its machine is gone. done says that the machine saw the job end.
	// It reports whether the service removes the runner by itself, so that
	// nothing is left to stop.
	Heard(ctx context.Context, rec *record, done bool) (removed bool)
}

// An idler is a service whose runners get jobs whatever labels they are
// given, with another whose runners do not. testpilot check --boot needs a
// runner that gets no job.
type idler interface {
	Idle() service
}

// A resting error is what a call gives while its service has had too many.
// Either the service turned it away, or it was never sent.
type resting struct{ until time.Time }

func (r resting) Error() string {
	return "the service has had too many calls, and takes none until " + r.until.Format(time.TimeOnly)
}

// restFor is how long a service is left alone when it does not say. GitHub
// asks for a minute, and only the tests change it.
var restFor = time.Minute

// A limit keeps calls from a service that has had too many, which may ban a
// program that carries on. No call waits for it. Each fails at once with a
// resting error, and whoever would try again waits until then.
type limit struct {
	mu      sync.Mutex
	until   time.Time // when the service takes calls again
	strikes int       // times in a row that it did not say how long to wait
}

// check fails while the service is to be left alone.
func (l *limit) check() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.until) {
		return resting{l.until}
	}
	return nil
}

// rest notes that the service turned a call away, and for how long. If it did
// not say, that is a minute, and twice as long each time in a row. No rest is
// longer than an hour, and a shorter one never ends a longer one.
func (l *limit) rest(wait time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	// Calls that were in flight together are turned away together, and
	// count once.
	first := !now.Before(l.until)
	if wait <= 0 && first {
		wait = restFor << min(l.strikes, 6)
		l.strikes++
	}
	wait = min(wait, time.Hour)
	if first {
		// Pools that share a service do not all come back at once.
		wait += rand.N(wait/10 + 1)
	}
	if until := now.Add(wait); until.After(l.until) {
		if first || until.Sub(l.until) > time.Second {
			slog.Warn("the service has had too many calls, and is left alone for a while", "until", until.Format(time.TimeOnly))
		}
		l.until = until
	}
	return resting{l.until}
}

// served notes that the service answered a call.
func (l *limit) served() {
	l.mu.Lock()
	l.strikes = 0
	l.mu.Unlock()
}

// A runner is one registration. Its key is whatever the machine needs to
// collect its job, and only the machine has to understand it.
type runner struct {
	name string
	id   int64 // GitHub's ID for it
	key  string
	gone bool // its machine no longer runs, so it has no job
}

// A script is a service reached by running a program with start, stop,
// check, setup, left, online or pause. See testpilot help services.
type script struct {
	path  string
	env   []string
	limit limit
}

// waitLine begins the line a script prints among its errors when its service
// has had too many calls. The seconds to stay away follow, if it said.
const waitLine = "::testpilot:: WAIT="

func (s *script) Start(ctx context.Context, name string, labels []string) (runner, error) {
	key, err := s.run(ctx, "start", "TESTPILOT_NAME="+name, "TESTPILOT_LABELS="+strings.Join(labels, ","))
	if err == nil && key == "" {
		err = fmt.Errorf("%s start printed nothing", s.path)
	}
	if err == nil && strings.ContainsAny(key, "\r\n") {
		err = fmt.Errorf("%s start printed more than one line", s.path)
	}
	return runner{name: name, key: key}, err
}

func (s *script) Stop(ctx context.Context, r runner) error {
	vars := []string{"TESTPILOT_NAME=" + r.name, "TESTPILOT_KEY=" + r.key}
	if r.gone {
		vars = append(vars, "TESTPILOT_GONE=yes")
	}
	_, err := s.run(ctx, "stop", vars...)
	return err
}

func (s *script) Check(ctx context.Context) (string, error) {
	return s.run(ctx, "check")
}

// Drops asks a script with the word online, which one that keeps its jobs
// waiting does not know.
func (s *script) Drops(ctx context.Context) bool {
	_, err := s.run(ctx, "online")
	return err == nil
}

func (s *script) Pause(ctx context.Context, r runner) error {
	_, err := s.run(ctx, "pause", "TESTPILOT_NAME="+r.name, "TESTPILOT_KEY="+r.key)
	return err
}

// left asks a script what a host's pools left at the service, in words for a
// person. A script that does not know the word has nothing to say.
func (s *script) left(ctx context.Context, host string) string {
	out, _ := s.run(ctx, "left", "TESTPILOT_HOST="+host)
	return out
}

func (s *script) run(ctx context.Context, verb string, vars ...string) (string, error) {
	if err := s.limit.check(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := command(ctx, s.path, verb)
	cmd.Env = slices.Concat(os.Environ(), s.env, vars)
	ownGroup(cmd)
	cmd.WaitDelay = 5 * time.Second
	var out, errs head
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		err = fmt.Errorf("%w\n%s", err, bytes.TrimSpace(errs.kept))
		if _, said, ok := strings.Cut(string(errs.kept), waitLine); ok {
			secs, _ := strconv.Atoi(strings.TrimSpace(strings.SplitN(said, "\n", 2)[0]))
			err = fmt.Errorf("%w\n%w", s.limit.rest(time.Duration(secs)*time.Second), err)
		}
	}
	if err == nil && out.more {
		err = fmt.Errorf("it printed more than %d KB", scriptMost>>10)
	}
	if err != nil {
		return "", fmt.Errorf("%s %s failed, %w", s.path, verb, err)
	}
	s.limit.served()
	return strings.TrimSpace(string(out.kept)), nil
}

// scriptMost is how much of what a script prints is held, of its answer and
// of its errors each. A key goes to the machine in a variable, and Linux takes
// none over 128 KB.
const scriptMost = 64 << 10

// A head holds the start of what is written to it, up to scriptMost, and
// notes whether there was more.
type head struct {
	kept []byte
	more bool
}

func (s *head) Write(p []byte) (int, error) {
	keep := min(len(p), scriptMost-len(s.kept))
	s.kept = append(s.kept, p[:keep]...)
	s.more = s.more || keep < len(p)
	return len(p), nil
}
