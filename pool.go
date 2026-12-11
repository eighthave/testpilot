package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"
)

// A pool keeps its slots filled with runners. While it runs it listens on
// LOG_DIR/<pool>.sock, where testpilot status and testpilot drain reach it.
type pool struct {
	cfg config
	svc service

	// A pool that is draining takes no new jobs, and stops once the ones it
	// has are done. Then it is gone.
	draining context.Context
	drain    context.CancelFunc
	gone     context.Context
	leave    context.CancelFunc

	mu    sync.Mutex
	slots []slot

	// calls holds a place for each call to the service that is in flight. A
	// pool that starts or stops has one for every slot, and no service
	// wants hundreds at once. GitHub turns away an App with more than 100,
	// and a host may run many pools, so each makes 8.
	calls chan struct{}

	tidying sync.WaitGroup // after runners that are gone

	// The first machine after the pool starts is told so, and its backend
	// then removes what an earlier run of the pool left behind.
	swept atomic.Bool

	// keeps is set for a service that fails a job when no runner is online.
	// leaving then holds the slots whose runners are to go offline, each
	// with what lets its machine go, or nil once it may.
	keeps   bool
	leaving map[int]func()
}

// A slot is what one runner is doing, as testpilot status shows it.
type slot struct {
	Pool       string    `json:"pool"`
	Slot       int       `json:"slot"`
	State      string    `json:"state"`
	Since      time.Time `json:"since"`
	Runner     string    `json:"runner"`
	Repository string    `json:"repository"`
	Job        string    `json:"job"`
	Memory     int64     `json:"memory"` // in bytes
}

func newPool(cfg config, svc service) *pool {
	p := &pool{cfg: cfg, svc: svc, slots: make([]slot, cfg.Size), calls: make(chan struct{}, 8), leaving: map[int]func(){}}
	p.draining, p.drain = context.WithCancel(context.Background())
	p.gone, p.leave = context.WithCancel(context.Background())
	return p
}

func (p *pool) set(n int, s slot) {
	s.Pool, s.Slot, s.Memory = p.cfg.Pool, n, p.cfg.Memory
	p.mu.Lock()
	p.slots[n] = s
	if !online(s) {
		delete(p.leaving, n)
	}
	p.mu.Unlock()
	p.settle()
}

func online(s slot) bool { return s.State == "idle" || s.State == "busy" }

// waits notes that slot n's machine waits to go offline, and what lets it.
func (p *pool) waits(n int, let func()) {
	p.mu.Lock()
	p.leaving[n] = let
	p.mu.Unlock()
	p.settle()
}

// free lets slot n's machine go whatever else is online, if it still waits.
func (p *pool) free(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if let := p.leaving[n]; let != nil {
		go let()
		p.leaving[n] = nil
	}
}

// spare reports whether slot n's idle runner may be stopped, which is when
// another stays online, and notes that it is to go. stays takes that back.
func (p *pool) spare(n int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	ok := !p.keeps || p.draining.Err() != nil || p.staying(n) > 0
	if ok {
		p.leaving[n] = nil
	}
	return ok
}

func (p *pool) stays(n int) {
	p.mu.Lock()
	delete(p.leaving, n)
	p.mu.Unlock()
}

// staying counts the runners that are online and not to go, apart from slot
// n's. The caller holds mu.
func (p *pool) staying(n int) (count int) {
	for i, s := range p.slots {
		if _, going := p.leaving[i]; i != n && online(s) && !going {
			count++
		}
	}
	return count
}

// settle lets the machines go that wait to, as long as one runner stays
// online. If all that are online wait, one of them is kept until another
// runner is online. A pool that drains keeps none.
func (p *pool) settle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.leaving) == 0 {
		return
	}
	kept := p.draining.Err() != nil || p.staying(-1) > 0
	for n, let := range p.leaving {
		if let == nil {
			continue
		}
		if !kept {
			kept = true
			continue
		}
		go let()
		p.leaving[n] = nil
	}
}

func (p *pool) get() []slot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.slots)
}

// turn waits for a place in calls, which the caller gives back with done.
func (p *pool) turn(ctx context.Context) (done func(), err error) {
	select {
	case p.calls <- struct{}{}:
		return func() { <-p.calls }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// room returns how many jobs the pool can have at once right now, and whether
// it takes any more. A slot that failed or waits has no runner for one, and
// a pool that drains has only the jobs that are running.
func (p *pool) room() (jobs int, more bool) {
	draining := p.draining.Err() != nil
	for _, s := range p.get() {
		if s.State == "busy" || !draining && (s.State == "starting" || s.State == "idle") {
			jobs++
		}
	}
	return jobs, !draining && jobs > 0
}

// errRunning ends the error of a pool that has another of its name.
var errRunning = errors.New("is already running")

// run keeps every slot filled until ctx is cancelled or the pool drains. It
// fails if a pool of the same name is already running.
func (p *pool) run(ctx context.Context) error {
	defer p.leave()
	if l, err := p.listen(); errors.Is(err, errRunning) {
		return err
	} else if err != nil {
		slog.Warn("testpilot status and drain cannot reach this pool", "err", err)
	} else if l != nil {
		defer l.Close()
		go p.serve(l)
	}
	if d, ok := p.svc.(dropper); ok && d.Drops(ctx) {
		if p.cfg.Size < 2 {
			return errLone
		}
		p.keeps = true
		// A pool that drains lets every machine go.
		go func() { <-p.draining.Done(); p.settle() }()
	}
	if l, ok := p.svc.(listener); ok {
		// It outlasts the slots, to hear how their last jobs ended.
		hearing, stop := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan struct{})
		go func() { l.Listen(hearing, p.room); close(done) }()
		defer func() { stop(); <-done }()
	}
	var wg sync.WaitGroup
	for n := range p.cfg.Size {
		wg.Go(func() { p.keepAlive(ctx, n) })
	}
	wg.Wait()
	p.tidying.Wait()
	return nil
}

func (p *pool) listen() (net.Listener, error) {
	if p.cfg.LogDir == "" {
		return nil, nil
	}
	path := socket(p.cfg.LogDir, p.cfg.Pool)
	if c, err := net.Dial("unix", path); err == nil {
		c.Close()
		return nil, fmt.Errorf("a pool named %s %w", p.cfg.Pool, errRunning)
	}
	// One that was killed leaves its socket behind.
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(path, 0o600)
}

// serve answers each connection with the pool's slots, in JSON. One that
// asks the pool to drain stays open until the pool is gone, which is how its
// caller learns of that.
func (p *pool) serve(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(patience))
			// No word is longer than this, so no more is read or held.
			word, _ := bufio.NewReader(io.LimitReader(c, int64(len("status\n")))).ReadString('\n')
			if word == "drain\n" {
				slog.Info("draining", "pool", p.cfg.Pool)
				p.drain()
			}
			json.NewEncoder(c).Encode(p.get())
			if word == "drain\n" {
				c.SetDeadline(time.Time{})
				defer context.AfterFunc(p.gone, func() { c.Close() })()
			}
			// Whatever the caller sent past its word is dropped, not held,
			// until either end goes or the deadline passes. On Windows a
			// close with it unread resets the connection, and the answer
			// is lost with it.
			io.Copy(io.Discard, c)
		}()
	}
}

func socket(dir, pool string) string { return filepath.Join(dir, pool+".sock") }

// patience is how long either end of a pool's socket waits for the other, so
// that a pool that has frozen does not freeze those that ask it.
const patience = 5 * time.Second

// ask sends one word to a running pool. The connection is the caller's to
// close.
func ask(path, word string) (net.Conn, []slot, error) {
	c, err := net.Dial("unix", path)
	if err != nil {
		return nil, nil, err
	}
	var slots []slot
	c.SetDeadline(time.Now().Add(patience))
	fmt.Fprintln(c, word)
	if err := json.NewDecoder(c).Decode(&slots); err != nil {
		c.Close()
		return nil, nil, err
	}
	// One that waits for a pool to drain may wait for hours.
	c.SetDeadline(time.Time{})
	return c, slots, nil
}

// running returns the slots of every pool with its logs in dir.
func running(dir string) ([]slot, error) {
	if dir == "" {
		return nil, nil
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.sock"))
	var all []slot
	for _, path := range paths {
		c, slots, err := ask(path, "status")
		if errors.Is(err, os.ErrPermission) {
			return nil, err
		} else if err != nil {
			continue // it is no longer running
		}
		c.Close()
		all = append(all, slots...)
	}
	return all, nil
}

// checkRoom fails if the pool's machines, with those of the host's other
// pools, could use more memory than the host can spare, which is all but a
// tenth. A host that runs out kills jobs.
func checkRoom(cfg config) error {
	total, _ := hostMemory()
	spare := total - total/10
	slots, err := running(cfg.LogDir)
	if err != nil || total == 0 {
		return err
	}
	if cores := runtime.NumCPU(); cfg.Size*cfg.CPUs > cores {
		slog.Warn("this pool's machines want more cores than it has, and will slow each other down", "want", cfg.Size*cfg.CPUs, "have", cores)
	}
	var others int64
	for _, s := range slots {
		if s.Pool != cfg.Pool {
			others += s.Memory
		}
	}
	if want := int64(cfg.Size) * cfg.Memory; want+others > spare {
		gb := func(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }
		return fmt.Errorf("this pool may use %s of memory and the host's other pools %s, but the host can spare only %s, so lower SIZE or MEMORY", gb(want), gb(others), gb(spare))
	}
	return nil
}

func showStatus(files []string) error {
	asJSON := len(files) > 0 && files[0] == "--json"
	if asJSON {
		files = files[1:]
	}
	vars, err := readFiles(files)
	if err != nil {
		return err
	}
	dir := logDir(vars)
	slots, err := running(dir)
	if err != nil {
		return err
	}
	if asJSON {
		for _, s := range slots {
			json.NewEncoder(os.Stdout).Encode(s)
		}
		return nil
	}
	if len(slots) == 0 {
		fmt.Printf("No pools are running with their logs in %s.\n", dir)
		return nil
	}
	return listSlots(os.Stdout, slots)
}

// mostListed is how many slots testpilot status lists.
const mostListed = 50

// states are what a slot can be doing, those that most want a look first.
var states = []string{"failed", "waiting", "starting", "busy", "stopped", "idle"}

// listSlots writes the table of testpilot status. A host with more slots
// than mostListed gets those that most want a look, and a count of the rest.
func listSlots(out io.Writer, slots []slot) error {
	var rest []string
	more := len(slots) - mostListed
	if more > 0 {
		slots = slices.Clone(slots)
		slices.SortStableFunc(slots, func(a, b slot) int {
			return cmp.Compare(slices.Index(states, a.State), slices.Index(states, b.State))
		})
		counts := map[string]int{}
		for _, s := range slots[mostListed:] {
			counts[s.State]++
		}
		for _, state := range states {
			if counts[state] > 0 {
				rest = append(rest, fmt.Sprint(counts[state], " ", state))
			}
		}
		slots = slots[:mostListed]
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "POOL\tSLOT\tSTATE\tFOR\tRUNNER\tREPOSITORY\tJOB")
	for _, s := range slots {
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n", s.Pool, s.Slot, s.State, time.Since(s.Since).Round(time.Second), s.Runner, s.Repository, s.Job)
	}
	if err := w.Flush(); err != nil || more <= 0 {
		return err
	}
	_, err := fmt.Fprintf(out, "And %d more (%s). testpilot status --json lists every one.\n", more, strings.Join(rest, ", "))
	return err
}

func drainPool(files []string) error {
	if len(files) == 0 {
		return errors.New("testpilot drain takes the pool's settings files, such as\n  testpilot drain host.env pools/linux.env")
	}
	vars, err := readFiles(files)
	if err != nil {
		return err
	}
	name, dir := vars["POOL"], logDir(vars)
	c, slots, err := ask(socket(dir, name), "drain")
	if errors.Is(err, os.ErrPermission) {
		return err
	} else if err != nil {
		return fmt.Errorf("no pool named %q is running with its logs in %s", name, dir)
	}
	defer c.Close()
	busy := 0
	for _, s := range slots {
		if s.State == "busy" {
			busy++
		}
	}
	fmt.Printf("Pool %s takes no more jobs, and has %d left to finish.\n", name, busy)
	io.Copy(io.Discard, c)
	fmt.Printf("Pool %s has drained.\n", name)
	return nil
}
