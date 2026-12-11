package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitHub answers the few API calls Testpilot makes.
type fakeGitHub struct {
	mu      sync.Mutex
	tokens  int
	created int
	deleted []string
	busy    bool
	slow    time.Duration                                     // how long a call takes
	flying  atomic.Int32                                      // calls in flight
	most    int32                                             // the most there were at once
	seen    []string                                          // every call, in order, but those that wait for news
	refuse  []refusal                                         // how the next calls are turned away, one for each
	hold    chan struct{}                                     // if set, calls not turned away wait until it closes
	log     string                                            // what a job printed, if not the usual few lines
	hook    func(w http.ResponseWriter, r *http.Request) bool // answers in the fake's place, if it wants to
	fakeActions
}

// A refusal is how GitHub turns a call away. It has had too many unless the
// body says otherwise.
type refusal struct {
	status int // 403 or 429
	header http.Header
	body   string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.hook != nil && f.hook(w, r) {
		return
	}
	if r.Method == "GET" && r.URL.Path == "/queue" {
		f.next(w, r)
		return
	}
	flying := f.flying.Add(1)
	defer f.flying.Add(-1)
	f.mu.Lock()
	f.most = max(f.most, flying)
	f.seen = append(f.seen, r.Method+" "+r.URL.Path)
	if len(f.refuse) > 0 {
		no := f.refuse[0]
		f.refuse = f.refuse[1:]
		f.mu.Unlock()
		maps.Copy(w.Header(), no.header)
		http.Error(w, cmp.Or(no.body, `{"message": "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`), no.status)
		return
	}
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	time.Sleep(f.slow)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.actions(w, r) {
		return
	}
	runners := "/orgs/acme/actions/runners"
	switch {
	case r.URL.Path == "/app/installations/42/access_tokens":
		f.tokens++
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"token": "ghs_test", "expires_at": time.Now().Add(time.Hour)})
	case r.Method == "GET" && r.URL.Path == "/app" && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey"):
		io.WriteString(w, `{"slug": "testpilot-acme"}`)
	case r.Method == "DELETE" && r.URL.Path == "/app/installations/42" && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey"):
		// An installation can be deleted once.
		if slices.Contains(f.deleted, r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		f.deleted = append(f.deleted, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	case r.Header.Get("Authorization") != "token ghs_test":
		http.Error(w, "bad token", http.StatusUnauthorized)
	case r.Method == "POST" && r.URL.Path == runners+"/generate-jitconfig":
		var body struct{ Name string }
		json.NewDecoder(r.Body).Decode(&body)
		f.created++
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"runner": map[string]any{"id": f.created}, "encoded_jit_config": "JIT-" + body.Name})
	case r.Method == "GET" && r.URL.Path == "/repos/acme/api/actions/runs/42/attempts/1/jobs":
		io.WriteString(w, `{"jobs": [
			{"runner_name": null, "created_at": "2026-12-09T23:10:00Z", "started_at": "2026-12-09T23:10:01Z"},
			{"id": 9, "runner_name": "testpilot-srv-a-linux-0-abc", "created_at": "2026-12-09T23:10:32Z", "started_at": "2026-12-09T23:15:36Z"}]}`)
	case r.Method == "GET" && r.URL.Path == "/repos/acme/api/actions/jobs/9/logs" && f.log != "":
		io.WriteString(w, f.log)
	case r.Method == "GET" && r.URL.Path == "/repos/acme/api/actions/jobs/9/logs":
		io.WriteString(w, "2026-12-09T21:19:13.1Z setting up\n2026-12-09T21:19:14.1Z \x1b[31mwent\x07 wrong\x1b[0m\n2026-12-09T21:19:15.1Z ##[error]exit code 1\n2026-12-09T21:19:16.1Z cleaning up\n")
	case r.Method == "GET" && r.URL.Path == runners+"/downloads":
		io.WriteString(w, `[{"filename": "actions-runner-osx-x64-2.338.2.tar.gz"}]`)
	case r.Method == "GET" && r.URL.Path == runners:
		json.NewEncoder(w).Encode(map[string]any{"total_count": 7})
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, runners+"/"):
		f.deleted = append(f.deleted, r.URL.Path)
		if f.busy {
			http.Error(w, "Runner is currently running a job", http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func newGitHub(t *testing.T, fake *fakeGitHub) *GitHub {
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	fake.url = srv.URL
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &GitHub{API: srv.URL, Target: "acme", AppID: "1", InstallID: "42", GroupID: 1, Key: key, HTTP: srv.Client()}
}

// writeScript writes a program, in shell or, on Windows, in PowerShell.
func writeScript(t *testing.T, sh, ps1 string) string {
	name, body := "backend.sh", "#!/bin/sh\n"+sh+"\n"
	if runtime.GOOS == "windows" {
		name, body = "backend.ps1", ps1+"\n"
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testConfig(run string) config {
	return config{Pool: "linux", Host: "srv-a", Labels: []string{"linux"}, Run: run, Backend: "backend.sh", Size: 4, Timeout: time.Minute}
}

// once runs one runner, and waits until all trace of it is gone.
func once(t *testing.T, p *pool, name string, n int) error {
	defer p.tidying.Wait()
	return p.once(t.Context(), name, n)
}

func TestOnce(t *testing.T) {
	fake := &fakeGitHub{}
	gh := newGitHub(t, fake)
	out := filepath.Join(t.TempDir(), "out")
	t.Setenv("GITHUB_APP_KEY", "/secret.pem")
	t.Setenv("GITHUB_TOKEN", "kept")
	cfg := testConfig(writeScript(t,
		`echo "Running job: test"; echo "$TESTPILOT_NAME $TESTPILOT_SLOT $TESTPILOT_KEY ${GITHUB_APP_KEY:-hidden} $GITHUB_TOKEN $IMAGE" > `+out,
		`"Running job: test"; $k = if ($env:GITHUB_APP_KEY) { $env:GITHUB_APP_KEY } else { 'hidden' }; "$env:TESTPILOT_NAME $env:TESTPILOT_SLOT $env:TESTPILOT_KEY $k $env:GITHUB_TOKEN $env:IMAGE" | Set-Content -Encoding ascii '`+out+`'`))
	cfg.Env = []string{"IMAGE=runner-linux"}

	if err := once(t, newPool(cfg, gh), "srv-a-linux-3-abc", 3); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	if want := "srv-a-linux-3-abc 3 JIT-testpilot-srv-a-linux-3-abc hidden kept runner-linux"; strings.TrimSpace(string(got)) != want {
		t.Errorf("backend saw %q, want %q", got, want)
	}
	if len(fake.deleted) != 1 {
		t.Errorf("deleted %v, want the one runner", fake.deleted)
	}

	once(t, newPool(cfg, gh), "srv-a-linux-3-def", 3)
	if fake.tokens != 1 {
		t.Errorf("fetched %d installation tokens, want 1", fake.tokens)
	}
}

// GitHub is asked how long a job waited, and whether it has a newer runner.
// A runner whose job is done is gone by itself, and one without a job is
// deleted.
func TestCallsForAJob(t *testing.T) {
	fake := &fakeGitHub{}
	cfg := testConfig(writeScript(t,
		`echo "Current runner version: '2.338.2'"; echo "Running job: test"; echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=42"; echo "::testpilot:: RUN_ATTEMPT=1"; echo "Job test completed with result: Succeeded"`,
		`"Current runner version: '2.338.2'"; "Running job: test"; "::testpilot:: REPOSITORY=acme/api"; "::testpilot:: RUN_ID=42"; "::testpilot:: RUN_ATTEMPT=1"; "Job test completed with result: Succeeded"`))
	cfg.LogDir = t.TempDir()
	p := newPool(cfg, newGitHub(t, fake))
	if err := once(t, p, "srv-a-linux-0-abc", 0); err != nil {
		t.Fatal(err)
	}
	p.cfg.Run = writeScript(t, "exit 0", "exit 0")
	once(t, p, "srv-a-linux-0-def", 0)
	want := []string{
		"POST /app/installations/42/access_tokens",
		"POST /orgs/acme/actions/runners/generate-jitconfig",
		"GET /repos/acme/api/actions/runs/42/attempts/1/jobs",
		"GET /orgs/acme/actions/runners/downloads",
		"POST /orgs/acme/actions/runners/generate-jitconfig",
		"DELETE /orgs/acme/actions/runners/2",
	}
	if !slices.Equal(fake.seen, want) {
		t.Errorf("GitHub was called with\n%s\nwant\n%s", strings.Join(fake.seen, "\n"), strings.Join(want, "\n"))
	}
	if runs, _ := recentRuns(cfg.LogDir, 10); len(runs) != 2 || runs[0].QueueMS == nil || *runs[0].QueueMS != 304000 || runs[1].QueueMS != nil {
		t.Errorf("the runs are %+v", runs)
	}
}

// A pool that starts or stops does not send its service a call for every
// slot at once.
func TestCallLimit(t *testing.T) {
	fake := &fakeGitHub{slow: 50 * time.Millisecond}
	cfg := testConfig(writeScript(t, "exit 0", "exit 0"))
	cfg.Size = 32
	p := newPool(cfg, newGitHub(t, fake))
	var wg sync.WaitGroup
	for n := range cfg.Size {
		wg.Go(func() { p.once(t.Context(), fmt.Sprint("slot-", n), n) })
	}
	wg.Wait()
	p.tidying.Wait()
	if fake.created != cfg.Size || len(fake.deleted) != cfg.Size {
		t.Errorf("GitHub made %d runners and deleted %d, want %d of each", fake.created, len(fake.deleted), cfg.Size)
	}
	if fake.most < 2 || fake.most > 8 {
		t.Errorf("%d calls were in flight at once, want up to 8", fake.most)
	}
}

// logs returns what is logged from now until the test ends.
func logs(t *testing.T) *strings.Builder {
	var logged strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &logged
}

// calls is how many calls GitHub has seen.
func (f *fakeGitHub) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seen)
}

// GitHub says in several ways that it has had too many calls, and for how
// long. Nothing is sent to it until then.
func TestRest(t *testing.T) {
	restFor = 500 * time.Millisecond
	defer func() { restFor = time.Minute }()
	var wg sync.WaitGroup
	for name, no := range map[string]refusal{
		"a 429 with Retry-After":   {status: 429, header: http.Header{"Retry-After": {"1"}}},
		"a 403 with Retry-After":   {status: 403, header: http.Header{"Retry-After": {"1"}}, body: "slow down"},
		"a spent hourly limit":     {status: 403, header: http.Header{"X-Ratelimit-Remaining": {"0"}}, body: "API rate limit exceeded"},
		"a 429 that names no time": {status: 429, body: "slow down"},
		"a 403 that names no time": {status: 403},
	} {
		fake := &fakeGitHub{refuse: []refusal{no}}
		gh := newGitHub(t, fake)
		wg.Go(func() {
			start := time.Now()
			if no.header.Get("X-Ratelimit-Remaining") != "" {
				// The limit starts over at a whole second, one or two from now.
				no.header.Set("X-Ratelimit-Reset", fmt.Sprint(start.Add(2*time.Second).Unix()))
			}
			if _, err := gh.Check(t.Context()); !errors.As(err, &resting{}) {
				t.Errorf("%s gave %v", name, err)
			}
			if _, err := gh.Check(t.Context()); !errors.As(err, &resting{}) || fake.calls() != 1 {
				t.Errorf("after %s the next call gave %v, and GitHub saw %d calls", name, err, fake.calls())
			}
			for gh.limit.check() != nil {
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := gh.Check(t.Context()); err != nil || time.Since(start) < 400*time.Millisecond {
				t.Errorf("%s was followed by a call after %v, which gave %v", name, time.Since(start), err)
			}
		})
	}
	wg.Wait()

	// A 403 for anything else is no reason to wait.
	fake := &fakeGitHub{refuse: []refusal{{status: 403, body: "Resource not accessible by integration"}}}
	gh := newGitHub(t, fake)
	if _, err := gh.Check(t.Context()); err == nil || errors.As(err, &resting{}) {
		t.Errorf("a 403 for want of a permission gave %v", err)
	}
	if _, err := gh.Check(t.Context()); err != nil {
		t.Errorf("the call after it gave %v", err)
	}
}

// A service that names no time is left alone for twice as long each time, and
// a shorter rest does not end a longer one.
func TestRestGrows(t *testing.T) {
	left := func(l *limit, wait time.Duration) time.Duration {
		return time.Until(l.rest(wait).(resting).until).Round(time.Minute)
	}
	var l limit
	if d := left(&l, 0); d != time.Minute {
		t.Errorf("the first rest is %v, want a minute", d)
	}
	// Calls that were in flight together count once.
	if d := left(&l, 0); d != time.Minute {
		t.Errorf("a second call turned away at the same time made it %v", d)
	}
	if d := left(&l, 20*time.Minute); d < 20*time.Minute || d > 22*time.Minute {
		t.Errorf("a longer rest made it %v", d)
	}
	if d := left(&l, time.Second); d < 20*time.Minute {
		t.Errorf("a shorter rest made it %v", d)
	}
	for _, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour} {
		l.until = time.Time{}
		if d := left(&l, 0); d < want || d > want+want/10+time.Minute {
			t.Errorf("a rest after %d others is %v, want about %v", l.strikes-1, d, want)
		}
	}
	l.until = time.Time{}
	l.served()
	if d := left(&l, 0); d != time.Minute {
		t.Errorf("after an answer the rest is %v, want a minute", d)
	}
	if d := left(&limit{}, 3*time.Hour); d > 66*time.Minute {
		t.Errorf("a rest of three hours is %v, want about an hour", d)
	}
}

// Calls that wait for their turn when GitHub says stop are not sent. The
// calls on their way are held until it has, so no turn comes free before.
// Up to 8 have a turn then, and one that has not yet sent its call does not.
func TestRestStopsQueuedCalls(t *testing.T) {
	fake := &fakeGitHub{}
	gh := newGitHub(t, fake)
	if _, err := gh.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	fake.mu.Lock()
	fake.seen, fake.refuse, fake.hold = nil, []refusal{{status: 429, header: http.Header{"Retry-After": {"30"}}}}, hold
	fake.mu.Unlock()
	go func() {
		for end := time.Now().Add(10 * time.Second); gh.limit.check() == nil && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		close(hold)
	}()
	cfg := testConfig(writeScript(t, "exit 0", "exit 0"))
	cfg.Size = 32
	p := newPool(cfg, gh)
	var wg sync.WaitGroup
	for n := range cfg.Size {
		wg.Go(func() { p.once(t.Context(), fmt.Sprint("slot-", n), n) })
	}
	wg.Wait()
	p.tidying.Wait()
	if n := fake.calls(); n < 1 || n > 8 {
		t.Errorf("GitHub saw %d calls, want only those of the 8 with a turn that were sent before it said stop", n)
	}
}

// A slot whose service has had too many calls waits, without a word about
// its backend, and its pool can still be drained and stopped.
func TestPoolRests(t *testing.T) {
	logged := logs(t)
	for _, how := range []string{"drained", "stopped"} {
		fake := &fakeGitHub{refuse: []refusal{{status: 429, header: http.Header{"Retry-After": {"600"}}}}}
		cfg := testConfig(writeScript(t, "exit 0", "exit 0"))
		cfg.Retry = time.Millisecond
		p := newPool(cfg, newGitHub(t, fake))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.run(ctx) }()
		for range 500 {
			if slots := p.get(); slots[0].State == "waiting" && slots[3].State == "waiting" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if state := p.get()[0].State; state != "waiting" {
			t.Fatalf("a slot that GitHub turned away is %s", state)
		}
		if how == "drained" {
			p.drain()
		} else {
			cancel()
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("the pool was not %s while GitHub rested", how)
		}
		cancel()
		if fake.calls() != 1 {
			t.Errorf("GitHub saw %d calls, want the one it turned away", fake.calls())
		}
	}
	if strings.Contains(logged.String(), "runner failed") {
		t.Errorf("a rest was logged as a runner that failed\n%s", logged)
	}
}

func TestOutputLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PowerShell takes too long to print this much")
	}
	gh := newGitHub(t, &fakeGitHub{})
	// What is printed goes to a file here, to be measured.
	printed, err := os.Create(filepath.Join(t.TempDir(), "printed"))
	if err != nil {
		t.Fatal(err)
	}
	defer func(out *os.File, most int64) { os.Stdout, maxPrinted = out, most }(os.Stdout, maxPrinted)
	os.Stdout, maxPrinted = printed, 64<<10

	// Each prints some 12 MB, which is twelve times LOG_SIZE here.
	for name, noise := range map[string]string{
		"long lines":       `yes "$(printf %01000d 0)" | head -n 12000`,
		"empty lines":      `yes '' | head -n 460000`,
		"one endless line": `head -c 12000000 /dev/zero | tr '\0' x; echo`,
		"binary":           `head -c 12000000 /dev/urandom; echo`,
	} {
		cfg := testConfig(writeScript(t, `echo "Running job: test"; `+noise+`; echo "Job test completed with result: Failed"`, ""))
		cfg.LogDir, cfg.LogSize = t.TempDir(), 1<<20
		printed.Truncate(0)
		printed.Seek(0, io.SeekStart)
		if err := once(t, newPool(cfg, gh), "loud", 0); err != nil {
			t.Fatal(err)
		}
		// What comes after the cut is still read.
		runs, _ := recentRuns(cfg.LogDir, 1)
		if len(runs) != 1 || runs[0].Result != "Failed" {
			t.Fatalf("with %s the runs are %+v", name, runs)
		}
		log, err := os.ReadFile(filepath.Join(cfg.LogDir, runs[0].Log))
		if size := int64(len(log)); err != nil || size > cfg.LogSize || (name != "one endless line" && size < cfg.LogSize*9/10) {
			t.Errorf("with %s the log has %d bytes, %v", name, size, err)
		}
		if n := strings.Count(string(log), "LOG_SIZE"); n != 1 || !strings.Contains(string(log), "# finished") {
			t.Errorf("with %s the log says %d times that it was cut, and ends %q", name, n, log[max(0, len(log)-200):])
		}
		// One line may pass the most, and one more says so.
		if fi, _ := printed.Stat(); fi.Size() < maxPrinted || fi.Size() > maxPrinted+2<<20 {
			t.Errorf("with %s %d bytes were printed", name, fi.Size())
		}
	}
}

// A line too long to hold does not hide the lines after it.
func TestLongLine(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	cfg := testConfig(writeScript(t, `head -c 2097152 /dev/zero | tr '\0' x; echo; echo "Running job: x"`, `'x' * 2MB; "Running job: x"`))
	if err := once(t, newPool(cfg, gh), "long", 0); err != nil {
		t.Errorf("a job after a long line gave %v", err)
	}
}

func TestNoJobIsAFailure(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	if err := once(t, newPool(testConfig(writeScript(t, "exit 0", "exit 0")), gh), "idle", 0); err != errNoJob {
		t.Errorf("a runner that took no job gave %v, want %v", err, errNoJob)
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("\x1b[31mred\x1b[0m\tand\x07 \x1b]0;title\r"); got != "red\tand ]0;title" {
		t.Errorf("got %q", got)
	}
}

func TestJobTimeout(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{busy: true})
	cfg := testConfig(writeScript(t, `sleep 1; echo "Running job: test"; sleep 60`, `Start-Sleep 1; "Running job: test"; Start-Sleep 60`))
	cfg.Timeout = 200 * time.Millisecond
	start := time.Now()
	if err := once(t, newPool(cfg, gh), "slow", 0); err != errTimeout {
		t.Errorf("got %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("backend took %v to stop", d)
	}
}

// A job that ran too long is the job's fault, so its slot does not pause.
func TestTimeoutIsNotAFailure(t *testing.T) {
	fake := &fakeGitHub{}
	cfg := testConfig(writeScript(t, `echo "Running job: test"; sleep 60`, `"Running job: test"; Start-Sleep 60`))
	cfg.Timeout, cfg.Retry = 200*time.Millisecond, time.Hour
	p := newPool(cfg, newGitHub(t, fake))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan bool)
	go func() { p.keepAlive(ctx, 0); close(done) }()
	created := func() int { fake.mu.Lock(); defer fake.mu.Unlock(); return fake.created }
	for range 200 {
		if created() >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	p.tidying.Wait()
	if created() < 2 {
		t.Error("the slot paused after a job ran too long")
	}
}

func TestIdleRunnerExpires(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	cfg := testConfig(writeScript(t, "sleep 60", "Start-Sleep 60"))
	cfg.Idle = 300 * time.Millisecond
	start := time.Now()
	if err := once(t, newPool(cfg, gh), "idle", 0); err != nil {
		t.Errorf("an expired runner is not a failure, got %v", err)
	}
	if d := time.Since(start); d < cfg.Idle || d > 10*time.Second {
		t.Errorf("idle runner lived %v, want about %v", d, cfg.Idle)
	}
}

func TestIdleTimeoutIsRead(t *testing.T) {
	e := env{vars: map[string]string{"IDLE_TIMEOUT": "30m", "LOG_DIR": "off"}}
	if cfg := e.config(); cfg.Idle != 30*time.Minute {
		t.Errorf("IDLE_TIMEOUT=30m gave %v", cfg.Idle)
	}
}

func TestBusyRunnerIsNotExpired(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{busy: true})
	cfg := testConfig(writeScript(t, "sleep 1", "Start-Sleep 1"))
	cfg.Idle = 100 * time.Millisecond
	start := time.Now()
	once(t, newPool(cfg, gh), "busy", 0)
	if d := time.Since(start); d < time.Second {
		t.Errorf("busy runner was cut short after %v", d)
	}
}

func TestBootTimeout(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	cfg := testConfig(writeScript(t, "sleep 60", "Start-Sleep 60"))
	cfg.Boot = 300 * time.Millisecond
	if err := once(t, newPool(cfg, gh), "stuck", 0); err != errBoot {
		t.Errorf("a machine that never started gave %v, want %v", err, errBoot)
	}

	cfg.Run = writeScript(t, "echo Listening for Jobs; echo Running job: test; sleep 1", `"Listening for Jobs"; "Running job: test"; Start-Sleep 1`)
	cfg.Boot = 20 * time.Second
	if err := once(t, newPool(cfg, gh), "fine", 0); err != nil {
		t.Errorf("a machine that started gave %v", err)
	}
}

func TestDrain(t *testing.T) {
	// The path of a socket must be short.
	t.Chdir(t.TempDir())
	gh := newGitHub(t, &fakeGitHub{})
	cfg := testConfig(writeScript(t,
		`echo "Listening for Jobs"; [ $TESTPILOT_SLOT = 0 ] && exec sleep 60; echo "Running job: test"; while [ ! -e go ]; do sleep 0.1; done; echo "Job test completed with result: Succeeded"`,
		`"Listening for Jobs"; if ($env:TESTPILOT_SLOT -eq 0) { Start-Sleep 60; exit }; "Running job: test"; while (-not (Test-Path go)) { Start-Sleep -Milliseconds 100 }; "Job test completed with result: Succeeded"`))
	cfg.Size, cfg.LogDir = 2, "."
	p := newPool(cfg, gh)
	done := make(chan bool)
	go func() { p.run(t.Context()); close(done) }()

	states := func() string {
		c, slots, err := ask("linux.sock", "status")
		if err != nil {
			return err.Error()
		}
		c.Close()
		return slots[0].State + " " + slots[1].State
	}
	wait := func(want string) {
		for range 300 {
			if states() == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("the slots are %q, want %q", states(), want)
	}
	wait("idle busy")
	if err := newPool(cfg, gh).run(t.Context()); !errors.Is(err, errRunning) {
		t.Errorf("a second pool of the same name gave %v", err)
	}
	c, _, err := ask("linux.sock", "drain")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	wait("stopped busy")
	// The pool keeps the connection for as long as a job runs. Tidying its
	// memory must not end it, as that would say that the pool has drained.
	runtime.GC()
	runtime.GC()
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the pool let go of a drain while a job ran, %v", err)
	}
	c.SetReadDeadline(time.Time{})
	os.WriteFile("go", nil, 0o600)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the pool never drained")
	}
	if runs, _ := recentRuns(".", 10); len(runs) != 2 || runs[1].Result != "Succeeded" {
		t.Errorf("the job was cut short, %+v", runs)
	}
	if _, _, err := ask("linux.sock", "status"); err == nil {
		t.Error("the pool still answers")
	}
	// Now it has drained, and says so by ending the connection.
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the pool is gone and did not end its drain, %v", err)
	}
}

// testpilot status lists 50 slots at most, those that want a look first, and
// counts the rest in a line. A host with fewer sees them all, as they are.
func TestStatusLength(t *testing.T) {
	var slots []slot
	for n := range 500 {
		state := "idle"
		switch {
		case n%100 == 99:
			state = "failed"
		case n%2 == 1:
			state = "busy"
		}
		slots = append(slots, slot{Pool: "linux", Slot: n, State: state})
	}
	var out strings.Builder
	if err := listSlots(&out, slots); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 52 {
		t.Fatalf("500 slots made %d lines, want a heading, 50 slots and a count", len(lines))
	}
	for n, line := range lines[1:6] {
		if !strings.Contains(line, "failed") {
			t.Errorf("line %d is %q, want the five that failed first", n+1, line)
		}
	}
	if last, want := lines[51], "And 450 more (200 busy, 250 idle). testpilot status --json lists every one."; last != want {
		t.Errorf("the last line is %q, want %q", last, want)
	}

	out.Reset()
	listSlots(&out, slots[:50])
	lines = strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 51 || !strings.Contains(lines[1], "idle") || !strings.Contains(lines[2], "busy") {
		t.Errorf("50 slots made %d lines, beginning %q", len(lines), lines[:3])
	}
}

// A pool keeps only as much from its socket as a word is long. Whoever sends
// more, and no end of line, is answered as one who asked for the status.
func TestSocketWord(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := testConfig(writeScript(t, `sleep 60`, `Start-Sleep 60`))
	cfg.Size, cfg.LogDir = 1, "."
	p := newPool(cfg, newGitHub(t, &fakeGitHub{}))
	l, err := p.listen()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go p.serve(l)

	c, err := net.Dial("unix", "linux.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte(strings.Repeat("x", 1<<10)))
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var slots []slot
	if err := json.NewDecoder(c).Decode(&slots); err != nil || len(slots) != 1 {
		t.Errorf("the pool answered %v, %v", slots, err)
	}
	// It waits for the caller to go, since closing first would lose the
	// answer on Windows.
	c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the pool closed with what was sent unread, %v", err)
	}
	if p.draining.Err() != nil {
		t.Error("the pool took it for a drain")
	}
}

func TestRunRecord(t *testing.T) {
	r := newRun(testConfig(""), "x", 0)
	r.start = time.Now().Add(-time.Second)
	for _, s := range []string{
		"Listening for Jobs",
		"::testpilot:: REPOSITORY=acme/api",
		"::testpilot:: RUN_ID=42",
		"::testpilot:: SERVER_URL=https://github.com",
		printable("::testpilot:: WORKFLOW=CI\x1b build"),
		"::testpilot:: SECRET=ignored",
		"Running job: test",
		"::testpilot:: REPOSITORY=evil/spoof",
		"Job test completed with result: Failed",
	} {
		r.line(s)
	}
	rec := r.finish(nil, false)

	if rec.Repository != "acme/api" || rec.Workflow != "CI build" || rec.Result != "Failed" {
		t.Errorf("got %+v", rec)
	}
	if rec.RunURL != "https://github.com/acme/api/actions/runs/42" {
		t.Errorf("run_url %q", rec.RunURL)
	}
	if rec.BootMS < 900 || rec.TotalMS < rec.BootMS {
		t.Errorf("boot_ms %d, total_ms %d", rec.BootMS, rec.TotalMS)
	}
}

// A command given to ssh on macOS gets a bare environment, so on a Mac each
// of the guest's scripts takes that of a login before its runner starts,
// and a job finds what a person at the machine finds. Elsewhere nothing is
// asked.
func TestGuestLoginEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	for _, system := range []string{"Darwin", "Linux"} {
		bin := t.TempDir()
		says := `echo "greeting=${GREETING:-none} first=${PATH%%:*}"`
		for name, does := range map[string]string{
			"uname": "echo " + system,
			// A login that prints a line of its own first, as some do, and
			// then does what it is asked.
			"login":          `echo welcome; exec env -i GREETING="hello there" PATH="/login/bin:$PATH" sh -c "$2"`,
			"run.sh":         says,
			"gitlab-runner":  says,
			"forgejo-runner": says,
			"java":           says,
		} {
			os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+does+"\n"), 0o755)
		}
		want := map[string]string{"Darwin": "greeting=hello there first=/login/bin", "Linux": "greeting=none first=" + bin}[system]
		for script, key := range map[string]string{
			"start-runner": "jit", "start-gitlab": "7 tok https://gitlab.example.com",
			"start-forgejo": "7 u-u tok https://forgejo.example.com self-hosted", "start-bitbucket": "u-1 id-1 sec-1 w-w r-r",
		} {
			cmd := exec.Command("bash", filepath.Join(here, script))
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "RUNNER_DIR="+bin,
				"SHELL="+filepath.Join(bin, "login"), "TESTPILOT_KEY="+key, "TESTPILOT_JOB_FILE="+filepath.Join(bin, "job"))
			if out, _ := cmd.CombinedOutput(); !strings.Contains(string(out), want) {
				t.Errorf("on %s the runner of %s did not start with %q\n%s", system, script, want, out)
			}
		}
	}
}

// testpilot status names the repository and the job as the records do, from
// what the runner of each service prints. Forgejo's names no job, and
// Bitbucket's knows a step only by its ID.
func TestSlotNamesAsRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	bin := t.TempDir()
	here, _ := filepath.Abs("images/guest")
	for name, prints := range map[string]string{
		"run.sh":         `echo "Running job: build"; GITHUB_REPOSITORY=acme/api GITHUB_JOB=build "$ACTIONS_RUNNER_HOOK_JOB_STARTED"; sleep 2`,
		"gitlab-runner":  `echo 'level=info msg="Checking for jobs... received" job=7 repo_url="https://gitlab.example.com/acme/team/api.git" job_name="build all"'`,
		"forgejo-runner": `echo 'level=info msg="task 7 repo is acme/api https://data.forgejo.org https://forgejo.example.com"'`,
		"java": `for a; do case $a in *directory.working=*) clone=${a#*=}/u-1/build/.git ;; esac; done
			mkdir -p "$clone"; printf '[remote "origin"]\n\turl = http://bitbucket.org/acme/api\n' > "$clone/config"
			echo '[2026-12-11 12:23:00,117] Runner version: 8.0.0'
			echo '[2026-12-11 12:23:10,637] Executing step. StepId{accountUuid={w-w}, repositoryUuid={r-r}, pipelineUuid={p-p}, stepUuid={s-1}}'
			echo '[2026-12-11 12:23:12,347] Updating step progress to BUILDING.'`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+prints+"\n"), 0o755)
	}
	for _, c := range []struct{ script, key, repository, job string }{
		{"start-runner", "jit", "acme/api", "build"},
		{"start-gitlab", "7 tok https://gitlab.example.com", "acme/team/api", "build all"},
		{"start-forgejo", "7 u-u tok https://forgejo.example.com self-hosted", "acme/api", ""},
		{"start-bitbucket", "u-1 id-1 sec-1 w-w r-r", "acme/api", "s-1"},
	} {
		cmd := exec.Command("bash", filepath.Join(here, c.script))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "RUNNER_DIR="+bin,
			"TESTPILOT_KEY="+c.key, "TESTPILOT_HOOK="+filepath.Join(here, "testpilot-job-hook.sh"), "TESTPILOT_JOB_FILE="+filepath.Join(bin, "job"))
		out, _ := cmd.CombinedOutput()
		r := newRun(testConfig(""), "x", 0)
		for line := range strings.Lines(string(out)) {
			r.line(strings.TrimSpace(line))
		}
		b, _ := json.Marshal(r.slot())
		var rec record
		json.Unmarshal(b, &rec)
		if r.job.IsZero() || rec.Repository != c.repository || rec.Job != c.job {
			t.Errorf("after %s the slot is %s\n%s", c.script, b, out)
		}
	}
}

func TestRunLog(t *testing.T) {
	fake := &fakeGitHub{}
	gh := newGitHub(t, fake)
	cfg := testConfig(writeScript(t,
		`echo "Listening for Jobs"; echo "Running job: test"; echo "::testpilot:: REPOSITORY=acme/api"; echo "::testpilot:: RUN_ID=42"; echo "::testpilot:: RUN_ATTEMPT=1"; echo "boot noise" >&2; echo "Job test completed with result: Succeeded"`,
		`"Listening for Jobs"; "Running job: test"; "::testpilot:: REPOSITORY=acme/api"; "::testpilot:: RUN_ID=42"; "::testpilot:: RUN_ATTEMPT=1"; [Console]::Error.WriteLine("boot noise"); "Job test completed with result: Succeeded"`))
	cfg.LogDir = t.TempDir()

	if err := once(t, newPool(cfg, gh), "srv-a-linux-0-abc", 0); err != nil {
		t.Fatal(err)
	}
	runs, err := recentRuns(cfg.LogDir, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("recentRuns gave %v, %v", runs, err)
	}
	rec := runs[0]
	if rec.Runner != "srv-a-linux-0-abc" || rec.Result != "Succeeded" {
		t.Errorf("record %+v", rec)
	}
	if len(fake.deleted) != 0 {
		t.Errorf("deleted %v, though GitHub removes a runner whose job is done", fake.deleted)
	}
	if rec.QueueMS == nil || *rec.QueueMS != 304000 {
		t.Errorf("queue_ms %v, want 304000", rec.QueueMS)
	}

	path := filepath.Join(cfg.LogDir, rec.Log)
	text, _ := os.ReadFile(path)
	for _, want := range []string{"# testpilot runner=srv-a-linux-0-abc", "boot noise", "# finished"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("run log lacks %q\n%s", want, text)
		}
	}
	if strings.Contains(string(text), "JIT-") {
		t.Error("the runner configuration leaked into the run log")
	}
	if fi, _ := os.Stat(path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("run log mode %v, want 0600", fi.Mode().Perm())
	}
}

func TestPrune(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"2026-10-01", "2026-11-09", "2026-12-09", "notes"} {
		os.Mkdir(filepath.Join(dir, d), 0o700)
	}
	prune(dir, time.Date(2026, 11, 9, 12, 0, 0, 0, time.Local))
	var left []string
	days, _ := os.ReadDir(dir)
	for _, d := range days {
		left = append(left, d.Name())
	}
	if got := strings.Join(left, " "); got != "2026-11-09 2026-12-09 notes" {
		t.Errorf("left %q", got)
	}
}

func TestTrim(t *testing.T) {
	dir := t.TempDir()
	for i, name := range []string{"2026-12-08/a.log", "2026-12-09/b.log", "2026-12-09/c.log", "2026-12-09/runs.jsonl", "mine/d.log"} {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, make([]byte, 100), 0o600)
		when := time.Now().Add(time.Duration(i) * time.Second)
		os.Chtimes(p, when, when)
	}
	trim(dir, 150)
	left, _ := filepath.Glob(filepath.Join(dir, "*", "*"))
	for i, p := range left {
		left[i] = filepath.Base(p)
	}
	if got := strings.Join(left, " "); got != "c.log runs.jsonl d.log" {
		t.Errorf("left %q", got)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "100": 100, "512MB": 512 << 20, "10gb": 10 << 30, "8G": 8 << 30} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"-1", "lots", "MB", "B", "G", ""} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) was accepted", in)
		}
	}
}

func TestCheckRoom(t *testing.T) {
	total, _ := hostMemory()
	if total < 1<<30 {
		t.Fatalf("the host has %d bytes of memory", total)
	}
	t.Chdir(t.TempDir())
	cfg := testConfig("")
	cfg.LogDir, cfg.Size, cfg.Memory = ".", 2, total/4
	if err := checkRoom(cfg); err != nil {
		t.Errorf("a pool with half the memory got %v", err)
	}

	// Another pool has the other half.
	l, err := net.Listen("unix", "other.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for c, err := l.Accept(); err == nil; c, err = l.Accept() {
			fmt.Fscanln(c, new(string))
			json.NewEncoder(c).Encode([]slot{{Pool: "other", Memory: total / 2}})
			c.Close()
		}
	}()
	if err := checkRoom(cfg); err == nil {
		t.Error("the pools may use all the memory")
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"250ms": 250 * time.Millisecond, "6h": 6 * time.Hour, "30d": 720 * time.Hour, "0": 0,
	} {
		if got, err := parseDuration(in); err != nil || got != want {
			t.Errorf("parseDuration(%q) = %v, %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"-5s", "1500"} {
		if _, err := parseDuration(in); err == nil {
			t.Errorf("parseDuration(%q) was accepted", in)
		}
	}
}

// A duration with no unit is refused by check, config and run alike, and 0
// and sizes go without one.
func TestDurationNeedsUnit(t *testing.T) {
	e := env{vars: map[string]string{"BOOT_TIMEOUT": "0", "IDLE_TIMEOUT": "0", "JOB_TIMEOUT": "90s", "LOG_SIZE": "100", "LOG_DIR": "off"}}
	if e.config(); strings.Contains(fmt.Sprint(e.errs), "unit") {
		t.Errorf("0, a unit and a size gave %v", e.errs)
	}
	path := filepath.Join(t.TempDir(), "linux.env")
	for _, key := range []string{"BOOT_TIMEOUT", "JOB_TIMEOUT", "IDLE_TIMEOUT", "RETRY_DELAY", "LOG_RETENTION"} {
		os.WriteFile(path, []byte("LOG_DIR=off\n"+key+"=\"30\"\n"), 0o600)
		for name, cmd := range map[string]func([]string) error{"check": check, "config": showConfig, "run": runPool} {
			if err := cmd([]string{path}); err == nil || !slices.Contains(strings.Split(err.Error(), "\n"), key+" needs a unit, such as "+durations[key]) {
				t.Errorf("testpilot %s with %s=30 gave %v", name, key, err)
			}
		}
	}
	// Any other bad duration is for check to name, and config shows the file.
	os.WriteFile(path, []byte("JOB_TIMEOUT=soon\n"), 0o600)
	if err := showConfig([]string{path}); err != nil {
		t.Errorf("testpilot config gave %v", err)
	}
}

// A setting renamed before 1.0.0 is refused by its old name, which says the
// new one, by check, config and run alike.
func TestRenamedSetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "linux.env")
	for old, now := range renamed {
		os.WriteFile(path, []byte("LOG_DIR=off\n"+old+"=1\n"), 0o600)
		for name, cmd := range map[string]func([]string) error{"check": check, "config": showConfig, "run": runPool} {
			if err := cmd([]string{path}); err == nil || !slices.Contains(strings.Split(err.Error(), "\n"), old+" is now "+now) {
				t.Errorf("testpilot %s with %s gave %v", name, old, err)
			}
		}
	}
}

func TestLoadReportsEveryProblem(t *testing.T) {
	_, _, err := load(map[string]string{"SIZE": "0", "RETRY_DELAY": "0", "LOG_DIR": "off"})
	for _, want := range []string{"POOL is not set", "RUN is not set", "GITHUB_APP_KEY is not set", "SIZE must be at least 1", "RETRY_DELAY must be longer than zero"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v lacks %q", err, want)
		}
	}
}

func TestPoolName(t *testing.T) {
	for name, ok := range map[string]bool{"linux-vm_2": true, "../linux": false, "my pool": false, strings.Repeat("x", 33): false} {
		_, _, err := load(map[string]string{"POOL": name, "LOG_DIR": "off"})
		if strings.Contains(err.Error(), "POOL must be") == ok {
			t.Errorf("POOL=%q gave %v", name, err)
		}
	}
}

func TestCheck(t *testing.T) {
	found, err := newGitHub(t, &fakeGitHub{}).Check(t.Context())
	if err != nil || !strings.Contains(found, "7 registered") {
		t.Errorf("Check = %q, %v", found, err)
	}
}

func TestQueueTime(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	wait, err := gh.QueueTime(t.Context(), record{Repository: "acme/api", RunID: "42", RunAttempt: "1", Runner: "srv-a-linux-0-abc"})
	if err != nil || wait != 304*time.Second {
		t.Errorf("QueueTime = %v, %v, want 5m4s", wait, err)
	}
	for _, c := range [][3]string{{"acme/api", "42", "other"}, {"evil/api", "42", "srv-a-linux-0-abc"}, {"acme/api", "../1", "srv-a-linux-0-abc"}} {
		if _, err := gh.QueueTime(t.Context(), record{Repository: c[0], RunID: c[1], RunAttempt: "1", Runner: c[2]}); err == nil {
			t.Errorf("QueueTime accepted %v", c)
		}
	}
}

func TestWhy(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	dir := t.TempDir()
	key := filepath.Join(dir, "app.pem")
	os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(gh.Key)}), 0o600)
	vars := map[string]string{"GITHUB_API": gh.API, "GITHUB_TARGET": "acme", "GITHUB_APP_ID": "1",
		"GITHUB_INSTALLATION_ID": "42", "GITHUB_APP_KEY": key, "LOG_DIR": dir}

	os.Mkdir(filepath.Join(dir, "2026-12-09"), 0o700)
	os.WriteFile(filepath.Join(dir, "2026-12-09", "runs.jsonl"), []byte(`
{"runner":"srv-a-linux-0-abc","pool":"linux","result":"Failed","repository":"acme/api","run_id":"42","run_attempt":"1"}
{"runner":"srv-a-linux-0-def","pool":"linux","result":"Succeeded"}
{"runner":"srv-a-vm-0-abc","pool":"vm","error":"it broke","log":"vm.log"}
`), 0o600)
	os.WriteFile(filepath.Join(dir, "vm.log"), []byte("the runner said\n"), 0o600)

	for _, c := range []struct{ pool, name, runner, log string }{
		{"", "", "srv-a-vm-0-abc", "the runner said"},
		{"linux", "", "srv-a-linux-0-abc", "setting up|went wrong|##[error]exit code 1"},
		{"", "srv-a-linux-0-abc", "srv-a-linux-0-abc", "setting up|went wrong|##[error]exit code 1"},
	} {
		vars["POOL"] = c.pool
		rec, err := findRun(vars, c.name, record.failed)
		if err != nil || rec.Runner != c.runner {
			t.Errorf("findRun %+v gave %q, %v", c, rec.Runner, err)
		}
		if got := strings.Join(jobLines(vars, rec, 30), "|"); got != c.log {
			t.Errorf("the log of %s is %q, want %q", c.runner, got, c.log)
		}
	}
	if _, err := findRun(vars, "nobody", record.failed); err == nil {
		t.Error("found a run by a runner that does not exist")
	}
	last := &tail{n: 2}
	io.WriteString(last, "a\nb\nc\n")
	if got := last.last(); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("the last two lines are %q", got)
	}
}

// testpilot why holds a job's last lines and no more of its log, however long
// the log and its lines are, be it GitHub's log or the runner's own. Here the
// log is some 45 MB, with a line of 1 MB near its end.
func TestWhyHoldsLittle(t *testing.T) {
	var log strings.Builder
	for n := range 600000 {
		fmt.Fprintf(&log, "2026-12-09T21:19:13.1Z line %d of a job that prints a great deal\n", n)
	}
	log.WriteString("2026-12-09T21:19:14.1Z " + strings.Repeat("x", 1<<20) + "\n")
	log.WriteString("2026-12-09T21:19:15.1Z ##[error]exit code 1\n2026-12-09T21:19:16.1Z cleaning up\n")

	fake := &fakeGitHub{log: log.String()}
	gh := newGitHub(t, fake)
	dir := t.TempDir()
	key := filepath.Join(dir, "app.pem")
	os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(gh.Key)}), 0o600)
	os.WriteFile(filepath.Join(dir, "vm.log"), []byte(fake.log), 0o600)
	vars := map[string]string{"GITHUB_API": gh.API, "GITHUB_TARGET": "acme", "GITHUB_APP_ID": "1",
		"GITHUB_INSTALLATION_ID": "42", "GITHUB_APP_KEY": key, "LOG_DIR": dir}

	for _, c := range []struct {
		from string
		rec  record
		last string // GitHub's log ends at the error, and the runner's own at its end
	}{
		{"GitHub", record{Runner: "srv-a-linux-0-abc", Repository: "acme/api", RunID: "42", RunAttempt: "1"}, "##[error]exit code 1"},
		{"the run log", record{Runner: "srv-a-vm-0-abc", Log: "vm.log"}, "cleaning up"},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		lines := jobLines(vars, c.rec, 30)
		runtime.ReadMemStats(&after)
		if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 8 {
			t.Errorf("reading from %s took %d MB of memory", c.from, used)
		}
		if len(lines) != 30 || lines[29] != c.last || !strings.HasPrefix(lines[0], "line 5999") {
			t.Fatalf("from %s came %d lines, from %.40q to %.40q", c.from, len(lines), lines[0], lines[len(lines)-1])
		}
		for _, line := range lines {
			if len(line) > 500 {
				t.Errorf("from %s came a line of %d bytes", c.from, len(line))
			}
		}
	}
}

// testpilot why reads no day older than the one that has the run. Reading a
// pipe that nobody writes to never ends, so the oldest day here is one.
func TestWhyReadsNoOlderDay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mkfifo")
	}
	dir := t.TempDir()
	for day, runs := range map[string]string{
		"2026-12-08": "",
		"2026-12-09": `{"runner":"srv-a-linux-0-abc","error":"it broke"}`,
		"2026-12-10": `{"runner":"srv-a-linux-0-def","result":"Succeeded"}`,
	} {
		os.Mkdir(filepath.Join(dir, day), 0o700)
		if runs != "" {
			os.WriteFile(filepath.Join(dir, day, "runs.jsonl"), []byte(runs+"\n"), 0o600)
		}
	}
	oldest := filepath.Join(dir, "2026-12-08", "runs.jsonl")
	if err := exec.Command("mkfifo", oldest).Run(); err != nil {
		t.Fatal(err)
	}
	found := make(chan string, 1)
	go func() {
		rec, _ := findRun(map[string]string{"LOG_DIR": dir}, "", record.failed)
		found <- rec.Runner
	}()
	select {
	case runner := <-found:
		if runner != "srv-a-linux-0-abc" {
			t.Errorf("found the run of %q", runner)
		}
	case <-time.After(3 * time.Second):
		t.Error("read a day older than the one that has the run")
		// A writer lets the reader go.
		if f, err := os.OpenFile(oldest, os.O_WRONLY, 0); err == nil {
			f.Close()
		}
	}
}

// The first machine a pool makes after it starts is told so, and no other
// is. That is when a backend removes what an earlier run of the pool left.
func TestSweepIsToldOnce(t *testing.T) {
	gh := newGitHub(t, &fakeGitHub{})
	told := filepath.Join(t.TempDir(), "told")
	cfg := testConfig(writeScript(t, `echo "Running job: test"; echo "$TESTPILOT_SLOT ${TESTPILOT_SWEEP:-no}" >> `+told,
		`"Running job: test"; $s = if ($env:TESTPILOT_SWEEP) { $env:TESTPILOT_SWEEP } else { 'no' }; "$env:TESTPILOT_SLOT $s" | Add-Content -Encoding ascii '`+told+`'`))
	p := newPool(cfg, gh)
	for _, slot := range []int{1, 0, 1} {
		if err := once(t, p, "srv-a-linux-x-abc", slot); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(told); strings.Join(strings.Fields(string(got)), " ") != "1 yes 0 no 1 no" {
		t.Errorf("the backends were told %q", got)
	}
	// A pool that starts again tells its first machine again.
	once(t, newPool(cfg, gh), "srv-a-linux-x-abc", 0)
	if got, _ := os.ReadFile(told); !strings.HasSuffix(strings.Join(strings.Fields(string(got)), " "), "0 yes") {
		t.Errorf("the backends were told %q", got)
	}
}

// A backend marks what it makes with who made it, and what is left is what
// bears the mark of a backend of this host that no longer runs. The number of
// a process is not enough, as another may have it by then.
func TestMark(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	out, err := exec.Command("bash", "-c", `. backends/lib.sh
		say() { if left "$2"; then echo "$1 left"; else echo "$1 not"; fi; if runs "$2"; then echo "$1 runs"; else echo "$1 stopped"; fi; }
		say mine "$(mark)"
		sleep 30 & other=$!
		theirs=$(mark $other)
		say live "$theirs"
		kill $other; wait $other 2>/dev/null
		say dead "$theirs"
		read -r host pid began <<<"$(mark)"
		say reused "$host $pid Thu Jan 1 00:00:00 1970"
		say elsewhere "elsewhere $pid $began"
		say bare "$host $pid"
		say empty ""`).CombinedOutput()
	want := "mine not|mine runs|live not|live runs|dead left|dead stopped|reused left|reused stopped|elsewhere not|elsewhere stopped|bare not|bare stopped|empty not|empty stopped"
	if got := strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", "|"); err != nil || got != want {
		t.Errorf("the marks read\n%s\n%v, want\n%s", out, err, want)
	}
}

// fakeDocker stands in for docker. It keeps containers and images as files of
// labels in a folder, which it returns after the folder that holds it. An
// image made from a container has the container's labels, and a container an
// image's, as with docker. It fails on what it does not know, as docker does.
// What a container prints is FAKE_SAYS, and one stays as if it still ran
// when FAKE_STAYS is set. The file runs has a line for each container that
// was run, with its name and the first word of each of its labels.
func fakeDocker(t *testing.T) (bin, state string) {
	bin, state = t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(state, "containers"), 0o700)
	os.MkdirAll(filepath.Join(state, "images"), 0o700)
	os.WriteFile(filepath.Join(bin, "docker"), []byte(`#!/usr/bin/env bash
set -euo pipefail
cd "$FAKE"
no() { echo "docker: $1" >&2; exit 125; }
file() { echo "images/$(echo "$1" | tr /: __)"; }
matches() { local f; for f in "${@:2}"; do grep -qxF "label ${f#label=}" "$1" || return 1; done; }
case $1 in
  ps)
    all='' filters=() format=''
    shift
    while [ $# -gt 0 ]; do
      case $1 in
        -a) all=yes; shift ;;
        --filter) filters+=("$2"); shift 2 ;;
        --format) format=$2; shift 2 ;;
        *) no "unknown flag $1" ;;
      esac
    done
    for c in containers/*; do
      [ -e "$c" ] || continue
      [ -n "$all" ] || grep -qx running "$c" || continue
      matches "$c" ${filters[@]+"${filters[@]}"} || continue
      line=${format//'{{.Names}}'/${c##*/}}
      echo "${line//'{{.Label "testpilot.made"}}'/$(sed -n 's/^label testpilot.made=//p' "$c")}"
    done ;;
  rm)
    [ "$2" = -f ] && [ $# = 3 ] || no "unknown use of rm"
    [ -e "containers/$3" ] || { echo "Error response from daemon: No such container: $3" >&2; exit 1; }
    rm "containers/$3"; echo "$3" ;;
  run)
    name=c$RANDOM labels=() gone='' image=''
    shift
    while [ $# -gt 0 ] && [ -z "$image" ]; do
      case $1 in
        --name) name=$2; shift 2 ;;
        --label) labels+=("$2"); shift 2 ;;
        --rm) gone=yes; shift ;;
        --init|-i|-it) shift ;;
        --network|--memory|--pids-limit|--log-driver|--cpuset-cpus|--cpus|-e|-v|--entrypoint) shift 2 ;;
        -*) no "unknown flag $1" ;;
        *) image=$1; shift ;;
      esac
    done
    [ -n "$image" ] || no "run needs an image"
    [ ! -e "containers/$name" ] || no "the name $name is already in use"
    {
      # The image's labels, but for those the container sets itself.
      if [ -e "$(file "$image")" ]; then
        while read -r label; do
          for l in ${labels[@]+"${labels[@]}"}; do [ "${l%%=*}" != "${label%%=*}" ] || continue 2; done
          echo "label $label"
        done < <(sed -n 's/^label //p' "$(file "$image")")
      fi
      for l in ${labels[@]+"${labels[@]}"}; do echo "label $l"; done
      echo running
    } > "containers/$name"
    echo "$name" $(sed -n 's/^label //p' "containers/$name" | cut -d' ' -f1) >> runs
    printf '%s\n' "${FAKE_SAYS:-}"
    [ -n "${FAKE_STAYS:-}" ] || { if [ -n "$gone" ]; then rm "containers/$name"; else sed -i.bak 's/^running$/exited/' "containers/$name" && rm "containers/$name.bak"; fi; } ;;
  image)
    [ "$2" = inspect ] || no "unknown use of image"
    echo sha256:0123 ;;
  commit)
    changes=()
    shift
    while [ "$1" = --change ]; do changes+=("$2"); shift 2; done
    [ $# = 2 ] && [ -e "containers/$1" ] || no "unknown use of commit"
    {
      echo "name $2"
      while read -r label; do
        for c in "${changes[@]}"; do [ "$c" != "LABEL ${label%%=*}=${c#*=}" ] || continue 2; done
        echo "label $label"
      done < <(sed -n 's/^label //p' "containers/$1")
      for c in "${changes[@]}"; do case $c in LABEL\ *) echo "label ${c#LABEL }" ;; ENV\ *) ;; *) no "unknown change $c" ;; esac; done
    } > "$(file "$2")" ;;
  images)
    [ "$2" = --filter ] && [ "$4" = --format ] && [ $# = 6 ] || no "unknown use of images"
    for i in images/*; do
      [ -e "$i" ] && matches "$i" "$3" && sed -n 's/^name //p' "$i"
    done ;;
  rmi) rm "$(file "$2")" ;;
  *) no "'$1' is not a docker command" ;;
esac
`), 0o755)
	return bin, state
}

// marks returns the mark of a backend that still runs, and of one that no
// longer does, as backends/lib.sh makes them.
func marks(t *testing.T) (live, dead string) {
	out, err := exec.Command("bash", "-c", `. backends/lib.sh; mark "$1"; sleep 30 & mark $!; kill $!`, "bash", fmt.Sprint(os.Getpid())).Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || len(lines) != 2 {
		t.Fatalf("no marks, %q, %v", out, err)
	}
	return lines[0], lines[1]
}

// When a pool starts, docker.sh removes the containers that an earlier run of
// the same pool left behind, and says so. It removes no other.
func TestDockerSweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	bin, state := fakeDocker(t)
	live, dead := marks(t)
	elsewhere := "elsewhere " + strings.SplitN(dead, " ", 2)[1]
	container := func(name string, labels ...string) {
		text := "exited\n"
		for _, l := range labels {
			text += "label " + l + "\n"
		}
		os.WriteFile(filepath.Join(state, "containers", name), []byte(text), 0o600)
	}
	there := func() string {
		names, _ := filepath.Glob(filepath.Join(state, "containers", "*"))
		for i := range names {
			names[i] = filepath.Base(names[i])
		}
		return strings.Join(names, " ")
	}
	run := func(env []string, args ...string) string {
		cmd := exec.Command("bash", append([]string{"backends/docker.sh"}, args...)...)
		cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE="+state,
			"IMAGE=testpilot/runner-linux", "POOL=linux", "SIZE=2", "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k"), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("docker.sh %v gave %s, %v", args, out, err)
		}
		return string(out)
	}
	done := "FAKE_SAYS=Job test completed with result: Succeeded"

	container("srv-a-linux-0-left00", "testpilot.pool=linux", "testpilot.made="+dead)
	container("srv-a-linux-7-left07", "testpilot.pool=linux", "testpilot.made="+dead) // from when SIZE was larger
	container("srv-a-linux-1-alive1", "testpilot.pool=linux", "testpilot.made="+live) // a second copy's
	container("srv-a-linux-vm-0-other", "testpilot.pool=linux-vm", "testpilot.made="+dead)
	container("srv-a-linux-0-0-other", "testpilot.pool=linux-0", "testpilot.made="+dead)
	container("srv-b-linux-0-other", "testpilot.pool=linux", "testpilot.made="+elsewhere)
	container("srv-a-linux-2-atry00") // testpilot try names its own like a slot's
	container("web", "testpilot.pool=linux")
	kept := "srv-a-linux-1-alive1 srv-a-linux-0-0-other srv-a-linux-vm-0-other srv-b-linux-0-other srv-a-linux-2-atry00 web"
	sorted := func(s string) string { f := strings.Fields(s); slices.Sort(f); return strings.Join(f, " ") }

	// Only a pool that starts looks for what was left.
	if out := run([]string{done, "TESTPILOT_NAME=srv-a-linux-0-new000"}); strings.Contains(out, "removed") || !strings.Contains(there(), "left00") {
		t.Errorf("a pool that was not starting removed something, %s", out)
	}
	out := run([]string{done, "TESTPILOT_NAME=srv-a-linux-0-new001", "TESTPILOT_SWEEP=yes"})
	if strings.Count(out, "removed") != 2 || !strings.Contains(out, "removed the container srv-a-linux-0-left00, which an earlier run of this pool left behind") || !strings.Contains(out, "srv-a-linux-7-left07") {
		t.Errorf("the pool said %s", out)
	}
	if got := sorted(there()); got != sorted(kept) {
		t.Errorf("after the pool started there are\n%s, want\n%s", got, sorted(kept))
	}
	// With nothing left it says nothing.
	if out := run([]string{done, "TESTPILOT_NAME=srv-a-linux-0-new002", "TESTPILOT_SWEEP=yes"}); strings.Contains(out, "removed") {
		t.Errorf("with nothing left the pool said %s", out)
	}

	// A pool's own container bears the pool's name and its backend's mark.
	// One that testpilot try makes bears neither. A machine that was kept
	// has the pool's name and no mark, so a container made from it is never
	// taken for one that was left, be it testpilot open's or a person's own.
	run([]string{"FAKE_SAYS=Job test completed with result: Failed", "KEEP=1", "TESTPILOT_NAME=srv-a-linux-0-kept00"})
	run([]string{"TESTPILOT_NAME=srv-a-linux-2-try000"}, "try", "true")
	run([]string{"FAKE_STAYS=yes", "TESTPILOT_NAME=srv-a-linux-0-kept00"}, "open")
	host := strings.Fields(live)[0]
	ran, _ := os.ReadFile(filepath.Join(state, "runs"))
	lines := strings.Split(strings.TrimSpace(string(ran)), "\n")
	last := lines[len(lines)-3:]
	if last[0] != "srv-a-linux-0-kept00 testpilot.pool=linux testpilot.made="+host || last[1] != "srv-a-linux-2-try000" ||
		!strings.HasSuffix(last[2], " testpilot.pool=linux testpilot.made=") {
		t.Errorf("the containers of a pool, of try and of open were labelled\n%s", strings.Join(last, "\n"))
	}
	opened := there()
	if out := run([]string{done, "TESTPILOT_NAME=srv-a-linux-0-new003", "TESTPILOT_SWEEP=yes"}); strings.Contains(out, "removed") || there() != opened || len(strings.Fields(opened)) != len(strings.Fields(kept))+1 {
		t.Errorf("a pool that started did not leave the machine of testpilot open alone, %s\n%s", out, there())
	}
}

// When a pool starts, qemu.sh removes the work folders that an earlier run of
// the same pool left behind, stops a QEMU of theirs that still runs, and says
// so. It removes no other folder. Here QEMU only sleeps, qemu-img only makes
// the file it is asked for, and the guest's runner ends at once.
func TestQemuSweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	bin, tmp := t.TempDir(), t.TempDir()
	for name, text := range map[string]string{
		"qemu-img":           `[ "$1 $2 $3 $4 $5 $6 $7" = "create -q -f qcow2 -F qcow2 -b" ] && [ -e "$8" ] && [ $# = 9 ] && : > "$9"`,
		"qemu-system-x86_64": `echo "$*" >> "$RAN"; exec sleep 30`,
		"ssh":                `case $* in *'exit 0') ;; *) echo "Job test completed with result: Succeeded" ;; esac`,
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755)
	}
	key, ran := filepath.Join(bin, "key"), filepath.Join(bin, "ran")
	os.WriteFile(key, nil, 0o600)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(free.Addr().String())
	free.Close()
	run := func(env []string, args ...string) string {
		cmd := exec.Command("bash", append([]string{"backends/qemu.sh"}, args...)...)
		cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+tmp, "RAN="+ran, "LOG_DIR=off",
			"IMAGE="+key, "SSH_KEY="+key, "ARCH=x64", "POOL=linux", "SIZE=2", "BASE_PORT="+port, "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k"), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("qemu.sh %v gave %s, %v", args, out, err)
		}
		return string(out)
	}

	live, dead := marks(t)
	elsewhere := "elsewhere " + strings.SplitN(dead, " ", 2)[1]
	// A QEMU that outlived its backend, and is ours to stop.
	orphan := exec.Command("sleep", "300")
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	gone := make(chan error, 1)
	go func() { gone <- orphan.Wait() }()
	defer orphan.Process.Kill()
	its, _ := exec.Command("bash", "-c", `. backends/lib.sh; mark "$1"`, "bash", fmt.Sprint(orphan.Process.Pid)).Output()

	folder := func(path string, files ...string) {
		os.MkdirAll(filepath.Join(tmp, path), 0o700)
		os.WriteFile(filepath.Join(tmp, path, "disk"), []byte("a disk"), 0o600)
		for i := 0; i < len(files); i += 2 {
			os.WriteFile(filepath.Join(tmp, path, files[i]), []byte(files[i+1]+"\n"), 0o600)
		}
	}
	folder("testpilot-qemu/linux/srv-a-linux-0-left00", "made", dead, "qemu", strings.TrimSpace(string(its)))
	folder("testpilot-qemu/linux/srv-a-linux-7-left07", "made", dead) // from when SIZE was larger
	stay := []string{
		"testpilot-qemu/linux/srv-a-linux-1-alive1", // a second copy's
		"testpilot-qemu/linux/srv-b-linux-0-other",
		"testpilot-qemu/linux/a-persons-own",
		"testpilot-qemu/linux-vm/srv-a-linux-vm-0-other",
		"testpilot-qemu/linux-0/srv-a-linux-0-0-other",
		"testpilot-qemu.Ab12Cd", // as testpilot try and open make theirs
	}
	folder(stay[0], "made", live)
	folder(stay[1], "made", elsewhere)
	folder(stay[2])
	folder(stay[3], "made", dead)
	folder(stay[4], "made", dead)
	folder(stay[5])
	there := func() string {
		var found []string
		for _, pattern := range []string{"testpilot-qemu/*/*", "testpilot-qemu.*"} {
			paths, _ := filepath.Glob(filepath.Join(tmp, pattern))
			for _, p := range paths {
				rel, _ := filepath.Rel(tmp, p)
				found = append(found, filepath.ToSlash(rel))
			}
		}
		slices.Sort(found)
		return strings.Join(found, " ")
	}
	all := there()
	slices.Sort(stay)

	// Only a pool that starts looks for what was left.
	if out := run([]string{"TESTPILOT_NAME=srv-a-linux-0-new000"}); strings.Contains(out, "removed") || there() != all {
		t.Errorf("a pool that was not starting removed something, %s", out)
	}
	out := run([]string{"TESTPILOT_NAME=srv-a-linux-0-new001", "TESTPILOT_SWEEP=yes"})
	if strings.Count(out, "removed") != 2 || !strings.Contains(out, "removed the folder of srv-a-linux-0-left00, which an earlier run of this pool left behind") || !strings.Contains(out, "srv-a-linux-7-left07") {
		t.Errorf("the pool said %s", out)
	}
	if got := there(); got != strings.Join(stay, " ") {
		t.Errorf("after the pool started there are\n%s, want\n%s", got, strings.Join(stay, " "))
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the QEMU of a machine that was left still runs")
	}
	// With nothing left it says nothing.
	if out := run([]string{"TESTPILOT_NAME=srv-a-linux-0-new002", "TESTPILOT_SWEEP=yes"}); strings.Contains(out, "removed") {
		t.Errorf("with nothing left the pool said %s", out)
	}

	// A pool's machine has its disk in the pool's own folder, and one of
	// testpilot try has it elsewhere, where no pool looks.
	run([]string{"TESTPILOT_NAME=srv-a-linux-2-try000"}, "try", "true")
	started, _ := os.ReadFile(ran)
	lines := strings.Split(strings.TrimSpace(string(started)), "\n")
	if pool, try := lines[len(lines)-2], lines[len(lines)-1]; !strings.Contains(pool, "file="+filepath.Join(tmp, "testpilot-qemu", "linux", "srv-a-linux-0-new002", "disk")) ||
		!strings.Contains(try, "file="+filepath.Join(tmp, "testpilot-qemu.")) {
		t.Errorf("the disks were at\n%s\n%s", pool, try)
	}
	if got := there(); got != strings.Join(stay, " ") {
		t.Errorf("at the end there are\n%s, want\n%s", got, strings.Join(stay, " "))
	}
}

// When a pool starts, tart.sh removes the machines that an earlier run of the
// same pool left behind, and says so. It removes no other. Here tart keeps
// each machine as a folder, fails as tart does for one that is not there or
// not running, and knows no more than what tart.sh asks of it.
func TestTartSweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	bin, home := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(bin, "tart"), []byte(`#!/usr/bin/env bash
set -euo pipefail
cd "$TART_HOME/vms"
no() { echo "tart: $1" >&2; exit 1; }
case $1 in
  clone) [ $# = 3 ] && [ -d "$2" ] && [ ! -e "$3" ] || no "cannot clone $2 to $3"; mkdir "$3" ;;
  set) [ $# = 6 ] && [ -d "$2" ] && [ "$3 $5" = "--cpu --memory" ] || no "cannot set $*" ;;
  run) vm=${*: -1}; [ -d "$vm" ] || no "the VM $vm does not exist"; echo $$ > "$vm/runs"; exec sleep 30 ;;
  ip) [ -e "$2/runs" ] || no "no address for $2"; echo 127.0.0.1 ;;
  stop) [ $# = 2 ] && [ -e "$2/runs" ] || no "the VM $2 is not running"; kill "$(cat "$2/runs")" 2>/dev/null || true; rm "$2/runs" ;;
  delete) [ $# = 2 ] && [ -d "$2" ] || no "the VM $2 does not exist"; rm -r "$2" ;;
  rename) [ $# = 3 ] && [ -d "$2" ] && [ ! -e "$3" ] || no "cannot rename $2 to $3"; mv "$2" "$3" ;;
  *) echo "tart: unknown command $1" >&2; exit 64 ;;
esac
`), 0o755)
	// The guest's runner says what its pool has noted, and how its job went.
	os.WriteFile(filepath.Join(bin, "ssh"), []byte(`#!/bin/sh
case $* in *'exit 0'|*sync) ;; *) ls "$TART_HOME/testpilot/macos" > "$HOME/noted" 2>/dev/null; echo "Job test completed with result: ${RESULT:-Succeeded}" ;; esac
`), 0o755)
	key := filepath.Join(bin, "key")
	os.WriteFile(key, nil, 0o600)
	run := func(env []string, args ...string) string {
		cmd := exec.Command("bash", append([]string{"backends/tart.sh"}, args...)...)
		cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "HOME="+home, "TART_HOME="+home,
			"IMAGE=image", "SSH_KEY="+key, "POOL=macos", "SIZE=2", "TESTPILOT_SLOT=0", "TESTPILOT_KEY=k"), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tart.sh %v gave %s, %v", args, out, err)
		}
		return string(out)
	}
	live, dead := marks(t)
	elsewhere := "elsewhere " + strings.SplitN(dead, " ", 2)[1]
	machine := func(name, pool, mark string) {
		os.MkdirAll(filepath.Join(home, "vms", name), 0o700)
		if mark != "" {
			os.MkdirAll(filepath.Join(home, "testpilot", pool), 0o700)
			os.WriteFile(filepath.Join(home, "testpilot", pool, name), []byte(mark+"\n"), 0o600)
		}
	}
	there := func() string {
		names, _ := filepath.Glob(filepath.Join(home, "vms", "*"))
		for i := range names {
			names[i] = filepath.Base(names[i])
		}
		return strings.Join(names, " ")
	}
	noted := func() string {
		b, _ := os.ReadFile(filepath.Join(home, "noted"))
		return strings.Join(strings.Fields(string(b)), " ")
	}

	machine("image", "", "")
	machine("srv-a-macos-0-left00", "macos", dead)
	machine("srv-a-macos-7-left07", "macos", dead) // from when SIZE was larger
	machine("srv-a-macos-1-alive1", "macos", live) // a second copy's
	machine("srv-b-macos-0-other", "macos", elsewhere)
	machine("srv-a-macos-vm-0-other", "macos-vm", dead)
	machine("srv-a-macos-0-0-other", "macos-0", dead)
	machine("srv-a-macos-2-atry00", "", "")      // testpilot try names its own like a slot's
	machine("open-srv-a-macos-0-kept00", "", "") // as testpilot open names its own
	machine("kept-srv-a-macos-0-kept00", "", "") // a machine that was kept
	machine("a-persons-own", "", "")
	os.WriteFile(filepath.Join(home, "testpilot", "macos", "srv-a-macos-0-nomore"), []byte(dead+"\n"), 0o600) // its machine is gone already
	all := there()
	stay := "a-persons-own image kept-srv-a-macos-0-kept00 open-srv-a-macos-0-kept00 srv-a-macos-0-0-other srv-a-macos-1-alive1 srv-a-macos-2-atry00 srv-a-macos-vm-0-other srv-b-macos-0-other"

	// Only a pool that starts looks for what was left.
	if out := run([]string{"TESTPILOT_NAME=srv-a-macos-0-new000"}); strings.Contains(out, "removed") || there() != all {
		t.Errorf("a pool that was not starting removed something, %s", out)
	}
	out := run([]string{"TESTPILOT_NAME=srv-a-macos-0-new001", "TESTPILOT_SWEEP=yes"})
	if strings.Count(out, "removed") != 2 || !strings.Contains(out, "removed the machine srv-a-macos-0-left00, which an earlier run of this pool left behind") || !strings.Contains(out, "srv-a-macos-7-left07") {
		t.Errorf("the pool said %s", out)
	}
	if got := there(); got != stay {
		t.Errorf("after the pool started there are\n%s, want\n%s", got, stay)
	}
	// While it ran, the pool had noted its own machine beside the two that
	// are not its to remove. With nothing left it says nothing.
	if got := noted(); got != "srv-a-macos-0-new001 srv-a-macos-1-alive1 srv-b-macos-0-other" {
		t.Errorf("the pool had noted %q", got)
	}
	if out := run([]string{"TESTPILOT_NAME=srv-a-macos-0-new002", "TESTPILOT_SWEEP=yes"}); strings.Contains(out, "removed") {
		t.Errorf("with nothing left the pool said %s", out)
	}

	// Neither a machine of testpilot try nor one that is kept is ever noted,
	// so no pool that starts can take it for one that was left.
	run([]string{"TESTPILOT_NAME=srv-a-macos-2-try000"}, "try", "true")
	if got := noted(); strings.Contains(got, "try000") {
		t.Errorf("a machine of testpilot try was noted, %q", got)
	}
	run([]string{"TESTPILOT_NAME=srv-a-macos-0-kept01", "RESULT=Failed", "KEEP=3"})
	if out := run([]string{"TESTPILOT_NAME=srv-a-macos-0-new003", "TESTPILOT_SWEEP=yes"}); strings.Contains(out, "removed") || there() != strings.Replace(stay, "kept-srv-a-macos-0-kept00", "kept-srv-a-macos-0-kept00 kept-srv-a-macos-0-kept01", 1) {
		t.Errorf("a pool that started did not leave a kept machine alone, %s\n%s", out, there())
	}
	if got := noted(); got != "srv-a-macos-0-new003 srv-a-macos-1-alive1 srv-b-macos-0-other" {
		t.Errorf("at the end the pool had noted %q", got)
	}
}

// On Linux a backend reads when a process began from /proc, in ticks since
// the boot, as the time ps gives can move a second when the clock is set and
// a backend that still runs would then look gone. Here ps gives a new time
// each time it is asked. The process has spaces and brackets in its name.
func TestBornFromProc(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("only Linux has /proc")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\ndate +%s%N\n"), 0o755)
	path, _ := exec.LookPath("sleep")
	b, _ := os.ReadFile(path)
	sleeper := filepath.Join(bin, "a) (b c")
	os.WriteFile(sleeper, b, 0o755)
	cmd := exec.Command(sleeper, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	pid := cmd.Process.Pid

	out, err := exec.Command("bash", "-c", `PATH=$1:$PATH; . backends/lib.sh; m=$(mark $2); echo "$m"; if runs "$m" && ! left "$m"; then echo runs; fi`,
		"bash", bin, fmt.Sprint(pid)).Output()
	stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	want := fmt.Sprintf(" %d %s %s\nruns\n", pid, strings.TrimSpace(string(boot)), fields[19])
	if err != nil || !strings.HasSuffix(string(out), want) {
		t.Errorf("the mark read %q, %v, want it to end %q", out, err, want)
	}
}

// A backend knows that a job failed by what its runner prints.
func TestPassing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	for out, want := range map[string]int{
		"Job test completed with result: Succeeded":   0,
		"Job test completed with result: Failed\nbye": 99,
		strings.Repeat("x", 4095):                     0,
	} {
		cmd := exec.Command("bash", "-c", ". backends/lib.sh; passing")
		cmd.Stdin = strings.NewReader(out + "\n")
		got, _ := cmd.Output()
		if cmd.ProcessState.ExitCode() != want || string(got) != out+"\n" {
			t.Errorf("%q gave %d and %q, want %d", out, cmd.ProcessState.ExitCode(), got, want)
		}
	}
}

// A command given to ssh on macOS finds nothing in /usr/local/bin by its
// name alone, so the backends name the guest's script by its whole path,
// which is where the image build puts it.
func TestGuestCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	for given, want := range map[string]string{"": "/usr/local/bin/start-runner", "mine --flag": "mine --flag"} {
		cmd := exec.Command("bash", "-c", `. backends/lib.sh; echo "$GUEST_CMD"`)
		cmd.Env = append(os.Environ(), "GUEST_CMD="+given)
		if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("with GUEST_CMD=%q the guest is sent %q, %v, want %q", given, out, err, want)
		}
	}
	if setup, _ := os.ReadFile("images/guest/setup-unix.sh"); !strings.Contains(string(setup), `"$here/start-runner"`) || !strings.Contains(string(setup), " /usr/local/bin/\n") {
		t.Error("images/guest/setup-unix.sh no longer puts start-runner in /usr/local/bin")
	}
}

// A backend says so at once if it cannot read the key to its guests.
// A guest command gets its key, and then the backend's own standard input,
// whose end it can wait for. One that does not wait is not held up.
func TestGuestRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	run := func(guest string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
		cmd := exec.Command("bash", "-c", ". backends/lib.sh; guest() { "+guest+"; }; guest_run; echo over")
		cmd.Env = append(os.Environ(), "TESTPILOT_KEY=the key")
		in, _ := cmd.StdinPipe()
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, in, bufio.NewReader(out)
	}
	cmd, in, out := run(`read -r key; echo "got $key"; cat >/dev/null; echo released`)
	if line, _ := out.ReadString('\n'); line != "got the key\n" {
		t.Fatalf("the guest command got %q", line)
	}
	released := make(chan string)
	go func() { line, _ := out.ReadString('\n'); released <- line }()
	select {
	case line := <-released:
		t.Fatalf("the guest command went on to %q while standard input was open", line)
	case <-time.After(300 * time.Millisecond):
	}
	in.Close()
	if line := <-released; line != "released\n" {
		t.Errorf("after standard input ended the guest command printed %q", line)
	}
	cmd.Wait()

	cmd, in, out = run(`read -r key; echo "got $key"`)
	defer in.Close()
	out.ReadString('\n')
	over := make(chan string)
	go func() { line, _ := out.ReadString('\n'); over <- line }()
	select {
	case line := <-over:
		if line != "over\n" {
			t.Errorf("after the guest command it printed %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Error("a guest command that had ended was waited for, as standard input was open")
	}
	cmd.Process.Kill()
}

func TestKeyCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	key := filepath.Join(t.TempDir(), "key")
	cmd := exec.Command("bash", "-c", ". backends/lib.sh; key_check")
	cmd.Env = append(os.Environ(), "SSH_KEY="+key)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), key) {
		t.Errorf("a missing key gave %q, %v", out, err)
	}
	os.WriteFile(key, nil, 0o600)
	cmd = exec.Command("bash", "-c", ". backends/lib.sh; key_check")
	cmd.Env = append(os.Environ(), "SSH_KEY="+key)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("a key that can be read gave %q, %v", out, err)
	}
}

// qemu.sh starts no machine on a port that something else has, such as a pool
// with the same BASE_PORT, and says so. The programs it would run only note
// that they were.
func TestPortInUse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	bin := t.TempDir()
	ran := filepath.Join(bin, "ran")
	for _, name := range []string{"qemu-img", "qemu-system-x86_64", "ssh"} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho "+name+" >> "+ran+"\n"), 0o755)
	}
	key := filepath.Join(bin, "key")
	os.WriteFile(key, nil, 0o600)
	cmd := exec.Command("bash", "backends/qemu.sh")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "LOG_DIR=off",
		"IMAGE="+key, "SSH_KEY="+key, "ARCH=x64", "POOL=vm", "BASE_PORT="+port, "TESTPILOT_SLOT=0", "TESTPILOT_NAME=srv-a-vm-0-abc")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "port "+port+" is in use") || !strings.Contains(string(out), "BASE_PORT") {
		t.Errorf("a port that is taken gave %q, %v", out, err)
	}
	if got, _ := os.ReadFile(ran); len(got) > 0 {
		t.Errorf("it went on to run %q", got)
	}
}

// Every pool names its image with IMAGE, be it a name or a file.
func TestImageSetting(t *testing.T) {
	pools, _ := filepath.Glob("deploy/pools/*.env")
	for _, path := range pools {
		if vars, err := readFiles([]string{path}); err != nil || vars["IMAGE"] == "" {
			t.Errorf("%s sets no IMAGE, %v", path, err)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	for _, name := range []string{"docker.sh", "qemu.sh", "tart.sh"} {
		cmd := exec.Command("bash", "backends/"+name)
		cmd.Env = append(os.Environ(), "IMAGE=")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "set IMAGE") {
			t.Errorf("%s without IMAGE gave %q, %v", name, out, err)
		}
	}
}

// testpilot open runs the backend of a machine that was kept.
func TestOpen(t *testing.T) {
	t.Chdir(t.TempDir())
	run := writeScript(t, `echo "$1 $TESTPILOT_NAME $TESTPILOT_SLOT" > opened`,
		`"$($args[0]) $env:TESTPILOT_NAME $env:TESTPILOT_SLOT" | Set-Content -Encoding ascii opened`)
	os.WriteFile("p.env", []byte("SERVICE="+run+"\nPOOL=linux\nLABELS=x\nSIZE=3\nRUN="+run+"\n"), 0o600)
	if err := openKept([]string{"p.env"}); err == nil {
		t.Error("opened a machine when none was kept")
	}
	os.MkdirAll("logs/2026-12-09", 0o700)
	os.WriteFile("logs/2026-12-09/runs.jsonl", []byte(`{"runner":"srv-a-linux-0-abc","pool":"linux","kept":"yes"}`), 0o600)
	if err := openKept([]string{"p.env"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile("opened"); strings.TrimSpace(string(got)) != "open srv-a-linux-0-abc 3" {
		t.Errorf("the backend was run with %q", got)
	}
}

// testpilot try sends the files that git knows or would add, and no others.
func TestTry(t *testing.T) {
	t.Chdir(t.TempDir())
	run := writeScript(t, `cat > "$SENT"; echo "$1 $2 $GITHUB_APP_KEY$SERVICE_TOKEN" > tried; exit 7`, "")
	os.WriteFile("p.env", []byte("POOL=linux\nLABELS=x\nMEMORY=64MB\nRUN="+run+"\nSENT=sent.tar\nSERVICE_TOKEN=s3cret\n"), 0o600)
	err := tryCommand([]string{"p.env", "true"})
	if err == nil {
		t.Error("tried a folder that is not in git")
	}
	// Only try and open pass a status on, so only they keep 125 for their own.
	for cmd, want := range map[string]int{"try": 125, "open": 125, "check": 1} {
		if got := status(cmd, err); got != want {
			t.Errorf("testpilot %s ends its own failure with %d, want %d", cmd, got, want)
		}
	}
	os.Mkdir("sub", 0o700)
	for name, text := range map[string]string{".gitignore": "*.env\nsent.tar\n", "sub/new": "hello", "gone": ""} {
		os.WriteFile(name, []byte(text), 0o700)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "gone"}} {
		if err := exec.Command("git", args...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove("gone")

	f, err := packFiles()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var names []string
	for r := tar.NewReader(f); ; {
		h, err := r.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if !slices.Equal(names, []string{".gitignore", "sub/new"}) {
		t.Errorf("packed %q", names)
	}

	if runtime.GOOS == "windows" {
		return // PowerShell cannot read such input
	}
	if got := status("try", tryCommand([]string{"p.env", "make", "test"})); got != 7 {
		t.Errorf("a command that exits with 7 gave %d", got)
	}
	if got, _ := os.ReadFile("tried"); string(got) != "try cd && mkdir work && cd work && tar -xf - && (make test) \n" {
		t.Errorf("the backend was run with %q", got)
	}
	if fi, err := os.Stat("sent.tar"); err != nil || fi.Size() == 0 {
		t.Error("the backend got no files")
	}
}

// A backend exits as the command does, or with 125 if the machine never ran
// it. Here tart starts a machine unless its image is none, and ssh fails with
// 7 once the guest has answered.
func TestTryStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the backends need bash")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "tart"), []byte("#!/bin/sh\ncase $1 in clone) [ $2 != none ] ;; ip) echo 127.0.0.1 ;; run) exec sleep 5 ;; esac\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\ncase $* in *'exit 0') ;; *) exit 7 ;; esac\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "key"), nil, 0o600)
	env := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + bin, "SSH_KEY=" + filepath.Join(bin, "key"), "TESTPILOT_NAME=srv-a-macos-1-abc"}
	for image, want := range map[string]int{"macos": 7, "none": 125} {
		cmd := exec.Command("bash", "backends/tart.sh", "try", "make test")
		cmd.Env = append(env, "IMAGE="+image)
		cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("tart.sh with the image %s gave %d, want %d", image, got, want)
		}
	}
	// With no settings, no backend gets as far as a machine.
	for _, name := range []string{"docker.sh", "qemu.sh", "tart.sh"} {
		for word, want := range map[string]int{"try": 125, "open": 125, "": 1} {
			cmd := exec.Command("bash", "backends/"+name, word)
			cmd.Env = env[:2]
			cmd.Run()
			if got := cmd.ProcessState.ExitCode(); got != want {
				t.Errorf("%s %s with no settings gave %d, want %d", name, word, got, want)
			}
		}
	}
}

// GitHub turns old runners away, so there is a warning first, once a day.
func TestWarnOld(t *testing.T) {
	var logged strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(old)
	newGitHub(t, &fakeGitHub{}).warnOld(t.Context(), "2.338.2")
	if logged.Len() > 0 {
		t.Errorf("warned of the newest runner, %s", &logged)
	}
	gh := newGitHub(t, &fakeGitHub{})
	gh.warnOld(t.Context(), "2.330.0")
	gh.warnOld(t.Context(), "2.330.0")
	if strings.Count(logged.String(), "newest=2.338.2") != 1 {
		t.Errorf("got %q", &logged)
	}
}

func TestHelpTopics(t *testing.T) {
	for _, topic := range []string{"testpilot", "setup", "badge", "agents", "backends", "services", "images", "labels", "logs", "security"} {
		if _, err := helpFiles.ReadFile("help/" + topic + ".txt"); err != nil {
			t.Errorf("help %s: %v", topic, err)
		}
	}
}

// A translation may change the words of the help but not its commands.
func TestTranslations(t *testing.T) {
	commands := func(b []byte) (found []string) {
		for line := range strings.Lines(string(b)) {
			line, ok := strings.CutPrefix(line, "    ")
			if ok && line[0] != ' ' {
				line, _, _ = strings.Cut(strings.TrimSpace(line), "  ")
				if line[0] >= '1' && line[0] <= '9' && strings.Contains(line, ". ") {
					line = line[:2]
				}
				found = append(found, line)
			}
		}
		return found
	}
	names, _ := fs.Glob(helpFiles, "help/*/*.txt")
	if len(names) == 0 {
		t.Fatal("no translations are built in")
	}
	for _, name := range names {
		other, _ := helpFiles.ReadFile(name)
		english, err := helpFiles.ReadFile("help/" + path.Base(name))
		if err != nil {
			t.Errorf("%s translates a topic that does not exist", name)
		}
		if got, want := commands(other), commands(english); !slices.Equal(got, want) {
			t.Errorf("the commands in %s differ from the English\ngot  %q\nwant %q", name, got, want)
		}
	}
}

func TestLabelsIncludeSelfHosted(t *testing.T) {
	key := filepath.Join(t.TempDir(), "app.pem")
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}), 0o600)
	vars := map[string]string{
		"GITHUB_TARGET": "acme", "GITHUB_APP_ID": "1", "GITHUB_INSTALLATION_ID": "2", "GITHUB_APP_KEY": key,
		"POOL": "linux", "RUN": writeScript(t, "true", "exit 0"), "LOG_DIR": "off", "IMAGE": "runner-linux",
	}
	for in, want := range map[string]string{
		"linux,x64":             "self-hosted linux x64",
		"self-hosted,linux,x64": "self-hosted linux x64",
		"linux self-hosted":     "linux self-hosted",
		"Self-Hosted,linux":     "Self-Hosted linux",
	} {
		vars["LABELS"] = in
		cfg, _, err := load(vars)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(cfg.Env, func(kv string) bool { return strings.HasPrefix(kv, "GITHUB_APP_KEY=") }) {
			t.Error("the App's key would reach the backend")
		}
		if !slices.Contains(cfg.Env, "IMAGE=runner-linux") {
			t.Errorf("backend environment %v lacks IMAGE", cfg.Env)
		}
		if got := strings.Join(cfg.Labels, " "); got != want+" "+cfg.Host {
			t.Errorf("LABELS=%q gave %q, want %q and the host", in, got, want)
		}
	}
}

func TestReadFiles(t *testing.T) {
	dir := t.TempDir()
	host, pool := filepath.Join(dir, "host.env"), filepath.Join(dir, "linux.env")
	os.WriteFile(host, []byte("# host\nGITHUB_TARGET=acme\nSIZE=1\n"), 0o600)
	os.WriteFile(pool, []byte("export SIZE=3\n\nLABELS=\"linux, x64\"\nIMAGE='a b'\n"), 0o600)
	vars, err := readFiles([]string{host, pool})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"GITHUB_TARGET": "acme", "SIZE": "3", "LABELS": "linux, x64", "IMAGE": "a b"}
	if !maps.Equal(vars, want) {
		t.Errorf("read %v, want %v", vars, want)
	}
	os.WriteFile(pool, []byte("SIZE 3\n"), 0o600)
	if _, err := readFiles([]string{pool}); err == nil || !strings.Contains(err.Error(), "linux.env:1") {
		t.Errorf("a bad line gave %v", err)
	}
}

// A service script works as help services says, and its settings stay out
// of the machine.
func TestServiceScript(t *testing.T) {
	dir := t.TempDir()
	calls, machine := filepath.Join(dir, "calls"), filepath.Join(dir, "machine")
	path := writeScript(t,
		`echo "$1 $TESTPILOT_NAME labels=$TESTPILOT_LABELS key=$TESTPILOT_KEY gone=$TESTPILOT_GONE $SERVICE_TOKEN" >> `+calls+`
		[ "$1" = stop ] && [ "$IMAGE" = busy ] && { echo "the runner is busy" >&2; exit 1; }
		[ "$IMAGE" = full ] && { echo "::testpilot:: WAIT=90" >&2; exit 1; }
		[ "$IMAGE" = loud ] && { head -c 5000000 /dev/zero | tr '\0' x; head -c 5000000 /dev/zero | tr '\0' x >&2; exit; }
		[ "$1" = stop ] || echo "one job key"`,
		`"$($args[0]) $env:TESTPILOT_NAME labels=$env:TESTPILOT_LABELS key=$env:TESTPILOT_KEY gone=$env:TESTPILOT_GONE $env:SERVICE_TOKEN" | Add-Content -Encoding ascii '`+calls+`'
		if ($args[0] -eq 'stop' -and $env:IMAGE -eq 'busy') { [Console]::Error.WriteLine('the runner is busy'); exit 1 }
		if ($env:IMAGE -eq 'full') { [Console]::Error.WriteLine('::testpilot:: WAIT=90'); exit 1 }
		if ($env:IMAGE -eq 'loud') { 'x' * 5000000; [Console]::Error.WriteLine('x' * 5000000); exit }
		if ($args[0] -ne 'stop') { 'one job key' }`)
	t.Setenv("SERVICE_SECRET", "leaked")
	vars := map[string]string{
		"SERVICE": path, "SERVICE_TOKEN": "s3cret", "POOL": "linux", "LABELS": "linux", "LOG_DIR": "off",
		"RUN": writeScript(t, `echo "Running job: test"; echo "$TESTPILOT_KEY [$SERVICE_TOKEN$SERVICE_SECRET]" > `+machine,
			`"Running job: test"; "$env:TESTPILOT_KEY [$env:SERVICE_TOKEN$env:SERVICE_SECRET]" | Set-Content -Encoding ascii '`+machine+`'`),
	}
	cfg, svc, err := load(vars)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Labels = []string{"self-hosted", "linux"}
	if err := once(t, newPool(cfg, svc), "srv-a-linux-0-abc", 0); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(calls)
	want := "start srv-a-linux-0-abc labels=self-hosted,linux key= gone= s3cret\nstop srv-a-linux-0-abc labels= key=one job key gone=yes s3cret"
	if got := strings.TrimSpace(strings.ReplaceAll(string(got), "\r", "")); got != want {
		t.Errorf("the service saw\n%s\nwant\n%s", got, want)
	}
	if got, _ := os.ReadFile(machine); strings.TrimSpace(string(got)) != "one job key []" {
		t.Errorf("the machine saw %q, want the key and none of the service's settings", got)
	}

	vars["IMAGE"] = "busy"
	_, svc, _ = load(vars)
	if err := svc.Stop(t.Context(), runner{name: "x"}); err == nil || !strings.Contains(err.Error(), "the runner is busy") {
		t.Errorf("stopping a busy runner gave %v", err)
	}

	// A script that prints without end is not held whole. A key is short,
	// and one that is not is refused in words.
	vars["IMAGE"] = "loud"
	_, svc, _ = load(vars)
	if _, err := svc.Start(t.Context(), "x", nil); err == nil || !strings.Contains(err.Error(), "printed more than 64 KB") {
		t.Errorf("a script that printed 5 MB gave %.200v", err)
	}

	// A script says how long its service wants to be left alone.
	vars["IMAGE"] = "full"
	_, svc, _ = load(vars)
	_, err = svc.Check(t.Context())
	if r, ok := errors.AsType[resting](err); !ok || time.Until(r.until) < 89*time.Second || time.Until(r.until) > 100*time.Second {
		t.Errorf("a script whose service asked for 90 seconds gave %v", err)
	}
}

// A fakeService answers as Forgejo and GitLab do, and as http.sh expects.
type fakeService struct {
	url    string
	busy   atomic.Bool
	asked  atomic.Int32 // requests it has seen
	refuse atomic.Int32 // the status to turn the next one away with
	after  string       // the Retry-After that goes with it
}

func newService(t *testing.T) *fakeService {
	f := &fakeService{}
	busy := &f.busy
	var gone atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asked.Add(1)
		a := cmp.Or(r.Header.Get("Authorization"), r.Header.Get("PRIVATE-TOKEN"))
		if a != "Bearer s3cret" && a != "token s3cret" && a != "s3cret" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		if status := f.refuse.Swap(0); status != 0 {
			if f.after != "" {
				w.Header().Set("Retry-After", f.after)
			}
			http.Error(w, "slow down", int(status))
			return
		}
		forgejo := strings.HasPrefix(r.URL.Path, "/api/v1/orgs/acme/actions/runners")
		switch {
		case r.Method == "POST" && forgejo:
			var body struct {
				Name      string
				Ephemeral bool
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Name != "srv-a-linux-0-abc" || !body.Ephemeral {
				t.Errorf("Forgejo was sent %+v", body)
			}
			io.WriteString(w, `{"id": 7, "uuid": "u-u", "token": "tok"}`)
		case r.Method == "POST" && r.URL.Path == "/api/v4/user/runners":
			if r.FormValue("group_id") != "7" || r.FormValue("paused") == "" && r.FormValue("tag_list") != "self-hosted,my label" {
				t.Errorf("GitLab was sent %v", r.Form)
			}
			gone.Store(false)
			io.WriteString(w, `{"id": 7, "token": "tok"}`)
		case r.Method == "POST":
			io.WriteString(w, "key "+r.FormValue("name")+" "+r.FormValue("labels")+"\n")
		case gone.Load() && r.URL.Path != "/runners" && !strings.HasSuffix(r.URL.Path, "/actions/runners"):
			http.NotFound(w, r)
		case r.Method == "DELETE":
			if busy.Load() && r.URL.Path != "/runners/srv-a-linux-0-abc" {
				t.Error("a busy runner was deleted")
			}
			if busy.Load() {
				http.Error(w, "busy", http.StatusConflict)
				return
			}
			gone.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case busy.Load():
			io.WriteString(w, `{"status": "active", "job_execution_status": "active"}`)
		default:
			io.WriteString(w, `{"status": "idle", "job_execution_status": "idle"}`)
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

// Every script in services must do what Testpilot asks of it.
func TestServices(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts need bash")
	}
	keys := map[string]string{
		"http.sh":      "key srv-a-linux-0-abc self-hosted,my label",
		"forgejo.sh":   "7 u-u tok URL self-hosted my label",
		"gitlab.sh":    "7 tok URL",
		"bitbucket.sh": "u-1 id-1 sec-1 w-w",
	}
	scopes := map[string]string{"forgejo.sh": "orgs/acme", "gitlab.sh": "groups/7", "bitbucket.sh": "workspaces/acme"}
	// The ones that fail a job when no runner is online.
	drops := map[string]bool{"bitbucket.sh": true}
	// A service with a fake of its own, which is stricter than the shared one.
	fakes := map[string]*fakeService{"bitbucket.sh": &newBitbucket(t, scopes["bitbucket.sh"]).fakeService}
	paths, _ := filepath.Glob("services/*.sh")
	// lib.sh is what the others share.
	paths = slices.DeleteFunc(paths, func(p string) bool { return filepath.Base(p) == "lib.sh" })
	if len(paths) != len(keys) {
		t.Errorf("services holds %v, and only %d of them are tested", paths, len(keys))
	}
	restFor = 300 * time.Millisecond
	defer func() { restFor = time.Minute }()
	// The scripts are tried side by side, as each waits a while.
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, path := range paths {
		wg.Go(func() {
			fake := fakes[filepath.Base(path)]
			if fake == nil {
				fake = newService(t)
			}
			url, busy := fake.url, &fake.busy
			s := script{path: path, env: []string{"SERVICE_URL=" + url + "/", "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=" + scopes[filepath.Base(path)], "TMPDIR=" + t.TempDir()}}
			ctx := t.Context()

			// A service that has had too many requests is left alone for as
			// long as it asks, or as long as Testpilot does by itself.
			for _, after := range []string{"1", ""} {
				fake.after = after
				fake.refuse.Store(http.StatusTooManyRequests)
				start, asked := time.Now(), fake.asked.Load()
				var err error
				if after == "" {
					err = s.Stop(ctx, runner{name: "srv-a-linux-0-abc", key: "7 u-u tok"})
				} else {
					_, err = s.Start(ctx, "srv-a-linux-0-abc", nil)
				}
				if !errors.As(err, &resting{}) {
					t.Errorf("%s gave %v when its service had too many requests", path, err)
				}
				if _, err := s.Check(ctx); !errors.As(err, &resting{}) || fake.asked.Load() != asked+1 {
					t.Errorf("%s then gave %v, and its service saw %d more requests, want 1", path, err, fake.asked.Load()-asked)
				}
				for s.limit.check() != nil {
					time.Sleep(10 * time.Millisecond)
				}
				want := restFor
				if after != "" {
					want = time.Second
				}
				if d := time.Since(start); d < want {
					t.Errorf("%s left its service alone for %v, want %v", path, d, want)
				}
			}
			// One that fails some other way is not.
			fake.refuse.Store(http.StatusServiceUnavailable)
			if _, err := s.Check(ctx); err == nil || errors.As(err, &resting{}) {
				t.Errorf("%s check gave %v when its service was down", path, err)
			}

			r, err := s.Start(ctx, "srv-a-linux-0-abc", []string{"self-hosted", "my label"})
			if want := strings.Replace(keys[filepath.Base(path)], "URL", url, 1); err != nil || r.key != want {
				t.Errorf("%s start gave %q, %v, want %q", path, r.key, err, want)
			}
			busy.Store(true)
			if s.Stop(ctx, r) == nil {
				t.Errorf("%s stopped a busy runner", path)
			}
			busy.Store(false)
			for range 2 {
				if err := s.Stop(ctx, r); err != nil {
					t.Errorf("%s stop gave %v", path, err)
				}
			}
			if _, err := s.Check(ctx); err != nil {
				t.Errorf("%s check gave %v", path, err)
			}
			if got, want := s.Drops(ctx), drops[filepath.Base(path)]; got != want {
				t.Errorf("%s says %v when asked whether it drops jobs, want %v", path, got, want)
			}
			s.env[1] = "SERVICE_TOKEN=wrong"
			if _, err := s.Start(ctx, "x", nil); err == nil {
				t.Errorf("%s start accepted a bad token", path)
			}
			if _, err := s.Check(ctx); err == nil {
				t.Errorf("%s check accepted a bad token", path)
			}
		})
	}
}

// The cloud word hands its line to the other program and ends as it ends.
func TestCloud(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := cloud([]string{"status"}); err == nil || !strings.Contains(err.Error(), "not on this computer") {
		t.Errorf("without the program it said %v", err)
	}
	said := filepath.Join(dir, "said")
	os.WriteFile(filepath.Join(dir, "testpilot-cloud"), []byte("#!/bin/sh\necho \"$@\" > "+said+"\nexit 7\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	err := cloud([]string{"scan", "--fail-on", "high", "a folder"})
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 7 {
		t.Errorf("it ended with %v, and the program ended with 7", err)
	}
	if got, _ := os.ReadFile(said); string(got) != "scan --fail-on high a folder\n" {
		t.Errorf("the program was given %q", got)
	}
}

// Forgejo answers not found when Actions is off for a repository, and the
// script says what to look at.
func TestForgejoNotFound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the scripts need bash")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	s := script{path: "services/forgejo.sh", env: []string{"SERVICE_URL=" + srv.URL, "SERVICE_TOKEN=s3cret", "SERVICE_SCOPE=repos/acme/api"}}
	_, err := s.Check(t.Context())
	if err == nil || !strings.Contains(err.Error(), "Actions is turned on") || !strings.Contains(err.Error(), "repos/acme/api") {
		t.Errorf("check gave %v", err)
	}
}

// A dropService fails a job when none of its runners is online. Its machines
// and it write what happens to its runners into one file, in order.
type dropService struct{ events string }

func (d *dropService) note(what string, r runner) {
	f, _ := os.OpenFile(d.events, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, what, r.name)
	f.Close()
}

func (d *dropService) Start(ctx context.Context, name string, labels []string) (runner, error) {
	return runner{name: name, key: "key"}, nil
}

func (d *dropService) Stop(ctx context.Context, r runner) error {
	if !r.gone {
		d.note("down", r)
	}
	return nil
}

func (d *dropService) Check(ctx context.Context) (string, error) { return "ok", nil }
func (d *dropService) Drops(ctx context.Context) bool            { return true }
func (d *dropService) Pause(ctx context.Context, r runner) error { d.note("pause", r); return nil }

// said returns the events so far, and fails if they show a moment with no
// runner online after the first came, or a machine that went unpaused.
func (d *dropService) said(t *testing.T) []string {
	t.Helper()
	b, _ := os.ReadFile(d.events)
	events := strings.Fields(strings.ReplaceAll(string(b), " ", ":"))
	online := map[string]bool{}
	for i, e := range events {
		what, name, _ := strings.Cut(e, ":")
		switch what {
		case "up":
			online[name] = true
		case "down", "left":
			// One that never came online is stopped too.
			delete(online, name)
		}
		if len(online) == 0 && slices.Contains(events[:i], "up:"+name) {
			t.Fatalf("no runner was online after %q\n%s", e, b)
		}
		if what == "left" && !slices.Contains(events[:i], "pause:"+name) {
			t.Fatalf("%s went before new jobs were kept from it\n%s", name, b)
		}
	}
	return events
}

// dropPool runs a pool of two for a dropService, whose machines run the
// script. UP in it brings a machine's runner online. JOB gives it a job, at
// the end of which it prints that it is leaving, and goes when its standard
// input ends.
func dropPool(t *testing.T, script string, tweak func(*config)) (*pool, *dropService, chan error) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	d := &dropService{events: filepath.Join(t.TempDir(), "events")}
	job := `echo "Running job: test"; sleep 0.2; echo "::testpilot:: LEAVING"; cat >/dev/null; echo "left $TESTPILOT_NAME" >> ` + d.events + `; echo "Job test completed with result: Succeeded"`
	up := `echo "up $TESTPILOT_NAME" >> ` + d.events + `; echo "Listening for Jobs"`
	cfg := testConfig(writeScript(t, strings.NewReplacer("UP", up, "JOB", job).Replace(script), ""))
	cfg.Size, cfg.LogDir = 2, ""
	if tweak != nil {
		tweak(&cfg)
	}
	p := newPool(cfg, d)
	done := make(chan error, 1)
	go func() { done <- p.run(t.Context()) }()
	return p, d, done
}

// The machines of a pool whose service drops jobs all finish at once, over
// and over, and one runner is online all the same.
func TestLastOnlineStays(t *testing.T) {
	p, d, done := dropPool(t, "UP; JOB", nil)
	time.Sleep(3 * time.Second)
	if events := d.said(t); len(events) < 12 {
		t.Errorf("the machines did not take turns, %v", events)
	}
	p.drain()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the pool never drained, though a pool that drains lets every machine go")
	}
}

// Idle runners that expire together are replaced one after the other.
func TestLastOnlineDoesNotExpire(t *testing.T) {
	p, d, _ := dropPool(t, "UP; exec sleep 60", func(cfg *config) { cfg.Idle = 200 * time.Millisecond })
	time.Sleep(2 * time.Second)
	if events := d.said(t); !slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "down:") }) {
		t.Errorf("no idle runner was replaced, %v", events)
	}
	p.drain()
}

// A machine waits no longer than another may take to start, and a pool of
// one is refused.
func TestLastOnlineWaitsSoLong(t *testing.T) {
	start := time.Now()
	p, d, _ := dropPool(t, `[ $TESTPILOT_SLOT = 1 ] && exec sleep 60; UP; JOB; exec sleep 60`, func(cfg *config) { cfg.Boot = time.Second })
	left := func() bool { b, _ := os.ReadFile(d.events); return strings.Contains(string(b), "\nleft ") }
	for !left() {
		if time.Since(start) > 20*time.Second {
			t.Fatal("the last machine online was never let go")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if held := time.Since(start); held < time.Second {
		t.Errorf("the last machine online went after %v, with no other online", held)
	}
	p.drain()

	_, _, done := dropPool(t, "UP; JOB", func(cfg *config) { cfg.Size = 1 })
	select {
	case err := <-done:
		if err != errLone {
			t.Errorf("a pool of one gave %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a pool of one ran")
	}
}

// testpilot check refuses a pool of one for a service that drops jobs, as
// testpilot run does.
func TestCheckRefusesAPoolOfOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	service := writeScript(t, `case $1 in check) echo fine ;; online) ;; *) exit 2 ;; esac`, "")
	file := filepath.Join(t.TempDir(), "pool.env")
	for size, want := range map[string]error{"1": errLone, "2": nil} {
		os.WriteFile(file, []byte("SERVICE="+service+"\nRUN="+service+"\nPOOL=linux\nLABELS=linux\nLOG_DIR=off\nMEMORY=64MB\nSIZE="+size+"\n"), 0o600)
		if err := check([]string{file}); err != want {
			t.Errorf("check with SIZE=%s gave %v, want %v", size, err, want)
		}
	}
}

// Two machines finish together and no more jobs come. The one that was kept
// goes once the other's slot has an idle runner online.
func TestLastOnlineGoesWhenAnotherIs(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "job")
	p, d, _ := dropPool(t, `UP; if mkdir `+lock+`1 2>/dev/null || mkdir `+lock+`2 2>/dev/null; then JOB; else exec sleep 60; fi`, nil)
	defer p.drain()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		events := d.said(t)
		if n := len(slices.DeleteFunc(slices.Clone(events), func(e string) bool { return !strings.HasPrefix(e, "left:") })); n == 2 {
			return
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the machine that was kept never went, %v", events)
		}
	}
}
