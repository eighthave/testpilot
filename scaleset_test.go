package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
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
}

type fakeSet struct {
	id     int
	labels []label
}

// actions answers for the Actions service. It reports whether the call was
// one of its own.
func (f *fakeGitHub) actions(w http.ResponseWriter, r *http.Request) bool {
	path, ours := strings.CutPrefix(r.URL.Path, "/tenant/_apis/")
	part := append(strings.Split(path, "/"), "", "", "")
	auth := r.Header.Get("Authorization")
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	bad := func(why string) { http.Error(w, `{"message": "`+why+`"}`, http.StatusBadRequest) }
	var set *fakeSet
	for _, s := range f.sets {
		if strconv.Itoa(s.id) == part[2] {
			set = s
		}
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
	case !ours:
		return false
	case r.URL.Query().Get("api-version") != "6.0-preview":
		bad("no api-version")
	case auth != "Bearer "+f.admin:
		http.Error(w, "bad token", http.StatusUnauthorized)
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
