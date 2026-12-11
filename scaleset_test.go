package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeActions is GitHub's Actions service, which has the scale sets, with
// the two calls that lead to it. It turns away what GitHub would.
type fakeActions struct {
	url    string // of the fake itself
	cold   int    // how many times a new registration token is not known yet
	admin  string // the token for the service
	signed int    // how many times it was given out
	strict bool   // whether a scale set keeps only its name as a label
	forbid bool   // whether making a scale set is forbidden
	sets   map[string]*fakeSet
	made   int // scale sets that were made

	session  string           // the one that is open
	sessions int              // how many were opened
	token    string           // for the open session's messages
	renewed  int              // how many times it was changed for another
	queue    []map[string]any // the messages that are not deleted yet
	sent     int              // messages that were queued
	polls    int              // times the listener asked for news
	acquired []int64          // the jobs on offer that were asked for
	capacity string           // how many jobs the listener last said the pool takes
}

type fakeSet struct {
	id     int
	labels []label
}

// news queues a message about jobs for whoever listens.
func (f *fakeGitHub) news(jobs ...map[string]any) {
	body, _ := json.Marshal(jobs)
	f.sent++
	f.queue = append(f.queue, map[string]any{"messageId": f.sent, "messageType": "RunnerScaleSetJobMessages", "body": string(body), "statistics": map[string]int{"totalAssignedJobs": len(jobs)}})
}

// locked changes or reads the fake while a listener may be calling it.
func (f *fakeGitHub) locked(do func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	do()
}

// wait gives the listener a few seconds to get somewhere.
func (f *fakeGitHub) wait(t *testing.T, what string, there func() bool) {
	t.Helper()
	for range 500 {
		f.mu.Lock()
		ok := there()
		f.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("GitHub never saw %s", what)
}

// next answers the listener's wait for news, which GitHub holds open. A
// message comes again until it is deleted.
func (f *fakeGitHub) next(w http.ResponseWriter, r *http.Request) {
	last, _ := strconv.Atoi(r.URL.Query().Get("lastMessageId"))
	f.locked(func() { f.polls++ })
	for range 20 {
		f.mu.Lock()
		f.capacity = r.Header.Get("X-ScaleSetMaxCapacity")
		if f.token == "" || r.Header.Get("Authorization") != "Bearer "+f.token || r.URL.Query().Get("session") != f.session {
			f.mu.Unlock()
			http.Error(w, "the token has expired", http.StatusUnauthorized)
			return
		}
		for _, m := range f.queue {
			if m["messageId"].(int) > last {
				json.NewEncoder(w).Encode(m)
				f.mu.Unlock()
				return
			}
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	w.WriteHeader(http.StatusAccepted)
}

// actions answers for the Actions service. It reports whether the call was
// one of its own.
func (f *fakeGitHub) actions(w http.ResponseWriter, r *http.Request) bool {
	path, ours := strings.CutPrefix(r.URL.Path, "/tenant/_apis/")
	part := append(strings.Split(path, "/"), "", "", "", "")
	auth := r.Header.Get("Authorization")
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	bad := func(why string) { http.Error(w, `{"message": "`+why+`"}`, http.StatusBadRequest) }
	var set *fakeSet
	for _, s := range f.sets {
		if strconv.Itoa(s.id) == part[2] {
			set = s
		}
	}
	session := func() {
		reply(map[string]any{"sessionId": f.session, "messageQueueUrl": f.url + "/queue?session=" + f.session, "messageQueueAccessToken": f.token, "statistics": map[string]int{}})
	}
	answer := func(name string, s *fakeSet) map[string]any {
		return map[string]any{"id": s.id, "name": name, "runnerGroupId": 1, "labels": s.labels,
			"runnerSetting": map[string]bool{"ephemeral": true, "disableUpdate": true}}
	}
	switch {
	case r.Method == "POST" && r.URL.Path == "/orgs/acme/actions/runners/registration-token" && auth == "token ghs_test":
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"token": "reg"})
	case r.Method == "POST" && r.URL.Path == "/actions/runner-registration":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if f.cold > 0 || auth != "RemoteAuth reg" {
			f.cold--
			http.Error(w, "bad token", http.StatusUnauthorized)
		} else if body["url"] != f.url+"/acme" || body["runner_event"] != "register" {
			bad("no such organization")
		} else {
			f.signed++
			claims := fmt.Sprintf(`{"exp": %d}`, time.Now().Add(time.Hour).Unix())
			f.admin = fmt.Sprint("e30.", base64.RawURLEncoding.EncodeToString([]byte(claims)), ".sig", f.signed)
			reply(map[string]string{"url": f.url + "/tenant/", "token": f.admin})
		}
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/queue/"):
		if f.token == "" || auth != "Bearer "+f.token {
			http.Error(w, "the token has expired", http.StatusUnauthorized)
			return true
		}
		f.queue = slices.DeleteFunc(f.queue, func(m map[string]any) bool { return fmt.Sprint(m["messageId"]) == r.URL.Path[len("/queue/"):] })
		w.WriteHeader(http.StatusNoContent)
	case !ours:
		return false
	case r.URL.Query().Get("api-version") != "6.0-preview":
		bad("no api-version")
	case r.Method == "POST" && part[3] == "acquirejobs" && set != nil:
		var ids []int64
		if f.token == "" || auth != "Bearer "+f.token {
			http.Error(w, "the token has expired", http.StatusUnauthorized)
		} else if json.NewDecoder(r.Body).Decode(&ids) != nil || len(ids) == 0 {
			bad("no jobs were asked for")
		} else {
			f.acquired = append(f.acquired, ids...)
			reply(map[string]any{"count": len(ids), "value": ids})
		}
	case auth != "Bearer "+f.admin:
		http.Error(w, "bad token", http.StatusUnauthorized)
	case r.Method == "POST" && part[3] == "sessions" && part[4] == "" && set != nil:
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["ownerName"] == "" {
			bad("the session has no owner")
		} else if f.session != "" {
			http.Error(w, `{"message": "The scale set already has an active session"}`, http.StatusConflict)
		} else {
			f.sessions++
			f.session, f.token = fmt.Sprint("session-", f.sessions), fmt.Sprint("queue-", f.sessions)
			session()
		}
	case part[3] == "sessions" && (set == nil || part[4] != f.session):
		http.NotFound(w, r)
	case r.Method == "PATCH" && part[3] == "sessions":
		f.renewed++
		f.token = fmt.Sprint("queue-", f.sessions, "-", f.renewed)
		session()
	case r.Method == "DELETE" && part[3] == "sessions":
		f.session, f.token = "", ""
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "GET" && path == scaleSets && r.URL.Query().Get("runnerGroupId") == "1":
		// Every name that has the one asked for in it, as nothing says that
		// GitHub's search is exact.
		found := []map[string]any{}
		for name, s := range f.sets {
			if strings.Contains(name, r.URL.Query().Get("name")) {
				found = append(found, answer(name, s))
			}
		}
		reply(map[string]any{"count": len(found), "value": found})
	case r.Method == "POST" && path == scaleSets && f.forbid:
		http.Error(w, `{"message": "Forbidden"}`, http.StatusForbidden)
	case r.Method == "POST" && path == scaleSets:
		var body struct {
			Name          string
			RunnerGroupID int
			Labels        []label
			RunnerSetting struct{ DisableUpdate bool }
		}
		json.NewDecoder(r.Body).Decode(&body)
		wrong := body.Name == "" || body.RunnerGroupID != 1 || len(body.Labels) == 0 || !body.RunnerSetting.DisableUpdate ||
			slices.ContainsFunc(body.Labels, func(l label) bool { return l.Name == "" || l.Type != "System" })
		switch {
		case wrong:
			bad("the scale set is not well formed")
			return true
		case f.sets[body.Name] != nil:
			http.Error(w, `{"message": "the runner group has a scale set of that name"}`, http.StatusConflict)
			return true
		default:
			f.made++
			set = &fakeSet{id: f.made}
			if f.sets == nil {
				f.sets = map[string]*fakeSet{}
			}
			f.sets[body.Name] = set
		}
		if set.labels = body.Labels; f.strict {
			set.labels = []label{{body.Name, "System"}}
		}
		reply(answer(body.Name, set))
	case r.Method == "DELETE" && part[1] == "runnerscalesets" && part[3] == "" && set != nil:
		for name, s := range f.sets {
			if s == set {
				delete(f.sets, name)
			}
		}
		f.deleted = append(f.deleted, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
	return true
}

// testScaleSet is the scale set of the pool linux on the host srv-a.
func testScaleSet(gh *GitHub) *scaleSet {
	return &scaleSet{gh: gh, name: "testpilot-srv-a.linux", labels: []string{"self-hosted", "srv-a", "linux", "x64"}, marks: []string{"srv-a", "linux"}}
}

// The Actions service is signed in to once, and again when it says the token
// is no good.
func TestScaleSetSignIn(t *testing.T) {
	fake := &fakeGitHub{}
	fake.cold = 1
	s := testScaleSet(newGitHub(t, fake))
	for range 3 {
		if id, _, err := s.find(t.Context()); id != 0 || err != nil {
			t.Fatalf("find gave %d, %v", id, err)
		}
	}
	if fake.signed != 1 {
		t.Errorf("signed in %d times, want 1", fake.signed)
	}
	fake.admin = "taken back"
	if _, _, err := s.find(t.Context()); err == nil {
		t.Error("a token that GitHub took back gave no error")
	}
	if _, _, err := s.find(t.Context()); err != nil || fake.signed != 2 {
		t.Errorf("after that, find gave %v and signed in %d times", err, fake.signed)
	}

	// A token that does not say when it runs out cannot be used.
	for _, token := range []string{"", "abc", "e30.e30.sig", "e30.!.sig"} {
		if at, err := expiry(token); err == nil {
			t.Errorf("the token %q runs out at %v", token, at)
		}
	}
}

// A token that GitHub does not know after a few tries is given up on.
func TestScaleSetSignInFails(t *testing.T) {
	fake := &fakeGitHub{}
	fake.cold = 9
	if _, _, err := testScaleSet(newGitHub(t, fake)).find(t.Context()); err == nil || fake.cold != 5 {
		t.Errorf("find gave %v after %d tries, want an error after 4", err, 9-fake.cold)
	}
}

func TestScaleSetEnsure(t *testing.T) {
	fake := &fakeGitHub{}
	s := testScaleSet(newGitHub(t, fake))
	ctx := t.Context()
	labels := func() string {
		_, has, _ := s.find(ctx)
		return strings.Join(names(has), ",")
	}
	for range 2 {
		if id, err := s.ensure(ctx); id != 1 || err != nil {
			t.Fatalf("ensure gave %d, %v", id, err)
		}
	}
	if fake.made != 1 || labels() != "linux,self-hosted,srv-a,testpilot-srv-a.linux,x64" {
		t.Errorf("GitHub made %d scale sets, and this one has the labels %s", fake.made, labels())
	}

	// The order and case of the labels do not matter.
	s.labels = []string{"X64", "linux", "Srv-A", "Self-Hosted"}
	calls := fake.calls()
	if id, err := s.ensure(ctx); id != 1 || err != nil || fake.calls() != calls+1 {
		t.Errorf("ensure gave %d, %v after %d calls, want only the one that looks", id, err, fake.calls()-calls)
	}
	// Other labels make it anew, as GitHub goes by those it was made with.
	s.labels = []string{"self-hosted", "srv-a", "linux", "vm"}
	if id, err := s.ensure(ctx); id != 2 || err != nil || len(fake.sets) != 1 || labels() != "linux,self-hosted,srv-a,testpilot-srv-a.linux,vm" {
		t.Errorf("ensure gave %d, %v, and the labels are %s", id, err, labels())
	}

	for range 2 {
		if err := s.drop(ctx); err != nil || len(fake.sets) != 0 {
			t.Errorf("drop gave %v, and left %v", err, fake.sets)
		}
	}
}

// A scale set of the pool's name that another program made is neither used,
// changed nor deleted, and neither is one whose name only begins the same.
func TestScaleSetForeign(t *testing.T) {
	fake := &fakeGitHub{}
	fake.sets = map[string]*fakeSet{"testpilot-srv-a.linux": {id: 7, labels: []label{{"testpilot-srv-a.linux", "System"}}}, "testpilot-srv-a.linux-2": {id: 8}}
	fake.made = 8
	s := testScaleSet(newGitHub(t, fake))
	if id, err := s.ensure(t.Context()); id != 0 || err == nil || !strings.Contains(err.Error(), "made by another program") {
		t.Errorf("ensure gave %d, %v", id, err)
	}
	if err := s.drop(t.Context()); err == nil || len(fake.sets) != 2 || fake.made != 8 {
		t.Errorf("drop gave %v, and GitHub has %v", err, fake.sets)
	}
}

// A GitHub that keeps only the name as a label has the pool say so.
func TestScaleSetLabelsDropped(t *testing.T) {
	logged := logs(t)
	fake := &fakeGitHub{}
	fake.strict = true
	s := testScaleSet(newGitHub(t, fake))
	if id, err := s.ensure(t.Context()); id != 1 || err != nil || !strings.Contains(logged.String(), "jobs must ask for it by its name") {
		t.Errorf("ensure gave %d, %v, and logged\n%s", id, err, logged)
	}
}

func TestScaleSetCheck(t *testing.T) {
	fake := &fakeGitHub{}
	s := testScaleSet(newGitHub(t, fake))
	found, err := s.Check(t.Context())
	if err != nil || !strings.Contains(found, "7 registered") || !strings.Contains(found, "\nGitHub let this host make and delete a runner scale set.\n") ||
		!strings.Contains(found, "scale set testpilot-srv-a.linux, which will be made when the pool starts, in runner group 1, with the labels linux, self-hosted, srv-a, testpilot-srv-a.linux, x64. Jobs reach it by the pool's labels as before, or by its name, as in\n  runs-on: testpilot-srv-a.linux") {
		t.Errorf("Check = %q, %v", found, err)
	}
	if fake.made != 1 || len(fake.sets) != 0 || !slices.Equal(fake.deleted, []string{"/tenant/_apis/runtime/runnerscalesets/1"}) {
		t.Errorf("Check made %d scale sets, left %v, and deleted %v", fake.made, fake.sets, fake.deleted)
	}
	s.ensure(t.Context())
	if found, err := s.Check(t.Context()); err != nil || !strings.Contains(found, "which is in runner group 1, with the labels") {
		t.Errorf("Check = %q, %v", found, err)
	}
	// One that GitHub will not let make a scale set fails.
	fake.forbid = true
	if _, err := s.Check(t.Context()); err == nil || !strings.Contains(err.Error(), "did not let this host make and delete the runner scale set testpilot-srv-a.linux.check") {
		t.Errorf("Check gave %v", err)
	}
}

func TestSite(t *testing.T) {
	for api, want := range map[string]string{
		"https://api.github.com":          "https://github.com",
		"https://api.acme.ghe.com":        "https://acme.ghe.com",
		"https://ghe.example.com/api/v3":  "https://ghe.example.com",
		"https://api.corp.example/api/v3": "https://api.corp.example",
		"http://127.0.0.1:8080":           "http://127.0.0.1:8080",
	} {
		if got := (&GitHub{API: api}).site(); got != want {
			t.Errorf("the site of %s is %s, want %s", api, got, want)
		}
	}
}

// listening listens for the scale set until the test ends or stop is called,
// for a pool that can have this many jobs, and takes more or not. It counts
// in asked how many times the listener wanted to know.
func listening(t *testing.T, s *scaleSet, jobs int, more bool) (stop func()) {
	s.pause = 10 * time.Millisecond
	asked.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Listen(ctx, func() (int, bool) { asked.Add(1); return jobs, more })
		close(done)
	}()
	stop = sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return stop
}

var asked atomic.Int32

var available = map[string]any{"messageType": "JobAvailable", "runnerRequestId": 7}

func TestListen(t *testing.T) {
	fake := &fakeGitHub{}
	s := testScaleSet(newGitHub(t, fake))
	s.file = filepath.Join(t.TempDir(), "linux.session")
	stop := listening(t, s, 4, true)

	// A job on offer is asked for, and its message deleted.
	fake.locked(func() { fake.news(available) })
	fake.wait(t, "the job be asked for", func() bool { return slices.Equal(fake.acquired, []int64{7}) && len(fake.queue) == 0 })
	fake.wait(t, "how many jobs the pool takes at once", func() bool { return fake.capacity == "4" })
	if id, _ := os.ReadFile(s.file); strings.TrimSpace(string(id)) != "session-1" {
		t.Errorf("the session is remembered as %q", id)
	}

	// The token for messages runs out, and the session goes on with another.
	fake.locked(func() {
		fake.token = "expired"
		fake.news(map[string]any{"messageType": "JobAvailable", "runnerRequestId": 8}, map[string]any{"messageType": "JobAssigned", "runnerRequestId": 7})
	})
	fake.wait(t, "the session renewed", func() bool { return slices.Equal(fake.acquired, []int64{7, 8}) && len(fake.queue) == 0 })
	// GitHub forgets the session, and another is opened.
	fake.locked(func() { fake.session, fake.token = "", "" })
	fake.wait(t, "a second session", func() bool { return fake.sessions == 2 })

	// Stopping closes the session, and leaves the scale set for the jobs
	// that wait for it.
	stop()
	if _, err := os.Stat(s.file); fake.session != "" || err == nil || len(fake.sets) != 1 || fake.made != 1 || fake.renewed != 1 {
		t.Errorf("after a stop the session is %q, renewed %d times, and the scale sets are %v", fake.session, fake.renewed, fake.sets)
	}
}

// A pool that takes no more jobs asks for none on offer, and says how many it
// has.
func TestListenWithoutRoom(t *testing.T) {
	fake := &fakeGitHub{}
	listening(t, testScaleSet(newGitHub(t, fake)), 2, false)
	fake.locked(func() { fake.news(available) })
	fake.wait(t, "the message deleted", func() bool { return len(fake.queue) == 0 && fake.capacity == "2" })
	if len(fake.acquired) != 0 {
		t.Errorf("a pool that takes no more asked for the jobs %v", fake.acquired)
	}
}

// A session that GitHub will not go on with is closed and another opened,
// after a pause, and what was not dealt with comes again.
func TestListenStartsOver(t *testing.T) {
	for name, fault := range map[string]struct {
		status int
		hits   func(r *http.Request) bool
	}{
		"a queue that turns every token away": {401, func(r *http.Request) bool { return r.Method == "GET" && r.URL.Path == "/queue" }},
		"a job that cannot be asked for":      {400, func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/acquirejobs") }},
		"a message that cannot be deleted":    {403, func(r *http.Request) bool { return r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/queue/") }},
	} {
		logged := logs(t)
		fake := &fakeGitHub{}
		var calls atomic.Int32
		fake.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if !fault.hits(r) {
				return false
			}
			calls.Add(1)
			http.Error(w, `{"message": "no"}`, fault.status)
			return true
		}
		fake.news(available)
		start := time.Now()
		stop := listening(t, testScaleSet(newGitHub(t, fake)), 1, true)
		fake.wait(t, "a third session after "+name, func() bool { return fake.sessions == 3 })
		// A session tries twice at most, once with a new token. The pause
		// after each is twice the one before, from 10 ms, so the eighth
		// comes after more than a second.
		time.Sleep(time.Until(start.Add(400 * time.Millisecond)))
		stop()
		if n := calls.Load(); n > 2*int32(fake.sessions) || fake.sessions > 7 || len(fake.queue) != 1 || strings.Count(logged.String(), "sending no news") != 1 {
			t.Errorf("with %s GitHub opened %d sessions and was asked %d times, has %d messages left, and the log is\n%s", name, fake.sessions, n, len(fake.queue), logged)
		}
	}
}

// News that cannot be read is not acted on in part, and is not deleted.
func TestListenUnreadable(t *testing.T) {
	for _, body := range []string{`[{"messageType":"JobAvailable","runnerRequestId":7},{"messageType":"JobAvailable","runnerRequestId":"8"}]`, `{"jobs": []}`} {
		fake := &fakeGitHub{}
		fake.sent = 1
		fake.queue = []map[string]any{{"messageId": 1, "messageType": "RunnerScaleSetJobMessages", "body": body}}
		stop := listening(t, testScaleSet(newGitHub(t, fake)), 1, true)
		fake.wait(t, "a second session", func() bool { return fake.sessions == 2 })
		stop()
		if len(fake.acquired) != 0 || len(fake.queue) != 1 {
			t.Errorf("of the news %s the jobs %v were asked for, and %d messages are left", body, fake.acquired, len(fake.queue))
		}
	}
}

// A fault that passes does not cost the session.
func TestListenKeepsItsSession(t *testing.T) {
	fake := &fakeGitHub{}
	var fault atomic.Value
	fault.Store("")
	fake.hook = func(w http.ResponseWriter, r *http.Request) bool {
		poll := r.Method == "GET" && r.URL.Path == "/queue"
		switch what := fault.Load(); {
		case what == "a bad gateway" && poll:
			http.Error(w, "bad gateway", http.StatusBadGateway)
		case what == "a dropped connection" && poll:
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				c.Close()
			}
		case what == "a renewal that must wait" && r.Method == "PATCH":
			// GitHub says so with a 403 as well as a 429.
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusForbidden)
		default:
			return false
		}
		fault.Store("")
		return true
	}
	listening(t, testScaleSet(newGitHub(t, fake)), 1, true)
	fake.wait(t, "a session", func() bool { return fake.session != "" })
	for n, what := range []string{"a bad gateway", "a dropped connection", "a renewal that must wait"} {
		fault.Store(what)
		fake.locked(func() {
			if what == "a renewal that must wait" {
				fake.token = "expired"
			}
			fake.news(map[string]any{"messageType": "JobAvailable", "runnerRequestId": 10 + n})
		})
		fake.wait(t, "the job be asked for after "+what, func() bool { return len(fake.acquired) == n+1 && len(fake.queue) == 0 })
		if fault.Load() != "" || fake.sessions != 1 {
			t.Errorf("after %s there were %d sessions", what, fake.sessions)
		}
	}
	// While GitHub is to be left alone the listener waits, and does not spin.
	if n := asked.Load(); n > 50 {
		t.Errorf("the listener went round %d times", n)
	}
}

// A pool that was killed left its session open. The next one closes it, and
// keeps its name until GitHub has let go of it.
func TestListenAfterKill(t *testing.T) {
	fake := &fakeGitHub{}
	fake.session, fake.token = "ghost", "taken"
	var down atomic.Bool
	down.Store(true)
	fake.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "DELETE" && strings.HasSuffix(r.URL.Path, "/sessions/ghost") && down.Load() {
			http.Error(w, "try later", http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	s := testScaleSet(newGitHub(t, fake))
	s.file = filepath.Join(t.TempDir(), "linux.session")
	os.WriteFile(s.file, []byte("ghost\n"), 0o600)
	listening(t, s, 1, true)
	fake.wait(t, "the scale set", func() bool { return fake.made == 1 })
	time.Sleep(100 * time.Millisecond)
	if id, _ := os.ReadFile(s.file); string(id) != "ghost\n" || fake.sessions != 0 {
		t.Errorf("while GitHub would not close the old session, the file says %q and %d sessions were opened", id, fake.sessions)
	}
	down.Store(false)
	fake.wait(t, "a session", func() bool { return fake.session == "session-1" })
}

// A pool that is stopped while GitHub opens its session closes it all the
// same.
func TestListenStoppedWhileOpening(t *testing.T) {
	fake := &fakeGitHub{slow: 100 * time.Millisecond}
	stop := listening(t, testScaleSet(newGitHub(t, fake)), 1, true)
	fake.wait(t, "a session asked for", func() bool {
		return slices.ContainsFunc(fake.seen, func(call string) bool { return strings.HasSuffix(call, "/sessions") })
	})
	stop()
	if fake.sessions != 1 || fake.session != "" {
		t.Errorf("GitHub opened %d sessions, and still has %q", fake.sessions, fake.session)
	}
}

// Only one program can listen. A second waits, and says why once.
func TestListenTaken(t *testing.T) {
	logged := logs(t)
	fake := &fakeGitHub{}
	fake.session, fake.token = "theirs", "theirs"
	stop := listening(t, testScaleSet(newGitHub(t, fake)), 1, true)
	fake.wait(t, "a session asked for a few times", func() bool {
		return len(slices.DeleteFunc(slices.Clone(fake.seen), func(call string) bool { return !strings.HasSuffix(call, "/sessions") })) >= 3
	})
	fake.locked(func() { fake.session, fake.token = "", "" })
	fake.wait(t, "a session", func() bool { return fake.session == "session-1" })
	stop()
	if strings.Count(logged.String(), "another program is listening") != 1 {
		t.Errorf("the log is\n%s", logged)
	}
}
