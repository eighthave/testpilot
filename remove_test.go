package main

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeProgram stands in for every program that remove runs. It records how it
// was called, fails a call that matches FAIL, and finds nothing if GONE is
// set.
const fakeProgram = `#!/bin/sh
call="${0##*/} $*"
echo "$call" >> "${0%/*}/calls"
case "$call" in
$FAIL) echo "it broke" >&2; exit 1 ;;
esac
[ -z "$GONE" ] || exit 1
case "$call" in
"systemctl list-units"*)
  echo "testpilot@linux.service loaded active running Testpilot runner pool linux"
  echo "testpilot@vm.service loaded failed failed Testpilot runner pool vm" ;;
"nft list"*) echo "table $4 $5 {" ;;
"docker network inspect --format {{.Name}}"*) echo testpilot ;;
"docker network inspect"*) echo srv-a-linux-0-abc ;;
"docker images"*) echo testpilot/runner-linux:latest; echo testpilot/kept:srv-a-linux-0-abc ;;
"id -u testpilot") echo 998 ;;
"du -sh"*) echo "41G	$3" ;;
esac
`

// fakeHost makes a host that Testpilot is set up on, in a temporary folder.
// PATH holds the fake programs and nothing else, so that no real one can run.
// It returns a way to run remove with an answer, and to read what it called.
func fakeHost(t *testing.T) (answer func(string) (string, error), calls func() string) {
	if runtime.GOOS != "linux" {
		t.Skip("testpilot remove is for Linux")
	}
	etc, opt, home, unit, bin, root := hostEtc, hostOpt, hostHome, hostUnit, hostBin, isRoot
	t.Cleanup(func() { hostEtc, hostOpt, hostHome, hostUnit, hostBin, isRoot = etc, opt, home, unit, bin, root })
	hostEtc, hostOpt, hostHome, hostUnit, hostBin = "etc", "opt", "home", "testpilot@.service", "testpilot"
	isRoot = func() bool { return true }

	// The path of a socket must be short.
	t.Chdir(t.TempDir())
	for _, dir := range []string{"etc/pools", "opt/backends", "home/logs"} {
		os.MkdirAll(dir, 0o700)
	}
	os.WriteFile(hostUnit, nil, 0o600)
	os.WriteFile(hostBin, nil, 0o700)

	fakes := t.TempDir()
	for _, name := range []string{"systemctl", "nft", "docker", "id", "userdel", "du"} {
		os.WriteFile(filepath.Join(fakes, name), []byte(fakeProgram), 0o700)
	}
	t.Setenv("PATH", fakes)
	t.Setenv("FAIL", "")
	t.Setenv("GONE", "")

	answer = func(s string) (string, error) {
		var out strings.Builder
		err := remove(nil, strings.NewReader(s), &out)
		return out.String(), err
	}
	calls = func() string {
		b, _ := os.ReadFile(filepath.Join(fakes, "calls"))
		return string(b)
	}
	return answer, calls
}

// connect writes the settings that testpilot setup github leaves.
func connect(t *testing.T, target string) *fakeGitHub {
	fake := &fakeGitHub{}
	gh := newGitHub(t, fake)
	os.WriteFile("etc/app.pem", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(gh.Key)}), 0o600)
	os.WriteFile("etc/host.env", []byte("GITHUB_API="+gh.API+"\nGITHUB_TARGET="+target+"\nGITHUB_APP_ID=1\nGITHUB_INSTALLATION_ID=42\nGITHUB_APP_KEY=etc/app.pem\n"), 0o600)
	return fake
}

// left names what remains of the fake host.
func left() string {
	names, _ := filepath.Glob("*")
	return strings.Join(names, " ")
}

const wholeHost = "etc home opt testpilot testpilot@.service"

func TestRemoveRefuses(t *testing.T) {
	answer, calls := fakeHost(t)
	if err := remove([]string{"/"}, strings.NewReader("y\n"), new(strings.Builder)); err == nil {
		t.Error("an argument was allowed")
	}
	isRoot = func() bool { return false }
	if _, err := answer("y\n"); err == nil || !strings.Contains(err.Error(), "must be run as root") {
		t.Errorf("without root, got %v", err)
	}
	if calls() != "" || left() != wholeHost {
		t.Errorf("it ran %q and left %q", calls(), left())
	}
}

// Whoever answers anything but yes keeps everything.
func TestRemoveAsksFirst(t *testing.T) {
	answer, calls := fakeHost(t)
	connect(t, "acme")
	for _, no := range []string{"", "\n", "n\n", "no\n", "yes please\n"} {
		out, err := answer(no)
		if err != nil || !strings.Contains(out, "Remove all of this? [y/N] Nothing was removed.") {
			t.Errorf("answering %q gave %v and\n%s", no, err, out)
		}
	}
	for _, changed := range []string{"disable", "daemon-reload", "delete", " rm", "rmi", "userdel"} {
		if strings.Contains(calls(), changed) {
			t.Errorf("it ran %s\n%s", changed, calls())
		}
	}
	if left() != wholeHost {
		t.Errorf("it left %q", left())
	}
}

// The list names what is there and nothing else.
func TestRemoveListsWhatIsThere(t *testing.T) {
	answer, _ := fakeHost(t)
	t.Setenv("GONE", "yes")
	os.RemoveAll("etc")
	os.RemoveAll("home")
	os.Remove(hostUnit)
	out, err := answer("n\n")
	if err != nil || !strings.Contains(out, "It removes\n\n    opt\n    testpilot\n\nDocker and QEMU stay") || strings.Contains(out, "running") {
		t.Errorf("got %v and\n%s", err, out)
	}
}

func TestRemove(t *testing.T) {
	answer, calls := fakeHost(t)
	fake := connect(t, "acme")
	l, err := net.Listen("unix", "home/logs/linux.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for c, err := l.Accept(); err == nil; c, err = l.Accept() {
			fmt.Fscanln(c, new(string))
			json.NewEncoder(c).Encode([]slot{{Pool: "linux", State: "busy"}, {Pool: "linux", State: "idle"}})
			c.Close()
		}
	}()

	out, err := answer("Yes\n")
	if err != nil {
		t.Fatal(err)
	}
	want := `This takes Testpilot off this host. It removes

    the pools testpilot@linux.service, testpilot@vm.service
    the service testpilot@.service
    the App's installation on GitHub, for acme
    the firewall table inet testpilot
    the firewall table bridge testpilot
    Docker's network testpilot
    Docker's images testpilot/runner-linux:latest, testpilot/kept:srv-a-linux-0-abc
    the user testpilot
    etc, 41G
    opt, 41G
    home, 41G
    testpilot, 41G

Docker and QEMU stay, and so do images that are not Testpilot's.
1 job is running and will be cut off. To let it finish, run testpilot drain first.

Remove all of this? [y/N] Removing the pools testpilot@linux.service, testpilot@vm.service.
Removing the service testpilot@.service.
Removing the App's installation on GitHub, for acme.
Removing the firewall table inet testpilot.
Removing the firewall table bridge testpilot.
Removing Docker's network testpilot.
Removing Docker's images testpilot/runner-linux:latest, testpilot/kept:srv-a-linux-0-abc.
Removing the user testpilot.
Removing etc, 41G.
Removing opt, 41G.
Removing home, 41G.
Removing testpilot, 41G.

GitHub still lists the App, which only a person can delete. Open
  https://github.com/organizations/acme/settings/apps/testpilot-acme/advanced
and press Delete GitHub App.
Testpilot is removed.
`
	if out != want {
		t.Errorf("it said\n%s\nwant\n%s", out, want)
	}
	// What it looked for comes first, and then what it changed.
	want = `systemctl list-units --all --plain --no-legend testpilot@*
nft list table inet testpilot
nft list table bridge testpilot
docker network inspect --format {{.Name}} testpilot
docker images --format {{.Repository}}:{{.Tag}} --filter reference=testpilot/*
id -u testpilot
du -sh etc
du -sh opt
du -sh home
du -sh testpilot
systemctl disable --now testpilot@linux.service testpilot@vm.service
systemctl daemon-reload
nft delete table inet testpilot
nft delete table bridge testpilot
docker network inspect --format {{range .Containers}}{{println .Name}}{{end}} testpilot
docker rm -f srv-a-linux-0-abc
docker network rm testpilot
docker images --format {{.Repository}}:{{.Tag}} --filter reference=testpilot/*
docker rmi testpilot/runner-linux:latest testpilot/kept:srv-a-linux-0-abc
userdel testpilot
`
	if calls() != want {
		t.Errorf("it ran\n%s\nwant\n%s", calls(), want)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != "/app/installations/42" {
		t.Errorf("on GitHub it deleted %v", fake.deleted)
	}
	if left() != "" {
		t.Errorf("it left %q", left())
	}

	// A second run finds nothing.
	t.Setenv("GONE", "yes")
	out, err = answer("")
	if err != nil || out != "There is nothing of Testpilot's to remove from this host.\n" {
		t.Errorf("a second run gave %v and\n%s", err, out)
	}
}

// A step that fails is reported, and the ones after it still run.
func TestRemoveCarriesOn(t *testing.T) {
	answer, calls := fakeHost(t)
	connect(t, "acme")
	os.WriteFile("etc/app.pem", []byte("not a key"), 0o600)
	t.Setenv("FAIL", "nft delete table inet testpilot")
	out, err := answer("y\n")
	for _, want := range []string{"some of Testpilot is still here", "GITHUB_APP_KEY cannot be read", "nft delete table inet testpilot failed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the error %v lacks %q", err, want)
		}
	}
	if !strings.Contains(calls(), "nft delete table bridge testpilot\n") || !strings.HasSuffix(calls(), "userdel testpilot\n") {
		t.Errorf("it ran\n%s", calls())
	}
	if left() != "" || strings.Contains(out, "Testpilot is removed") {
		t.Errorf("it left %q and said\n%s", left(), out)
	}
}

func TestRemoveFromGitHub(t *testing.T) {
	// A personal account keeps its Apps in another place.
	answer, _ := fakeHost(t)
	fake := connect(t, "acme/api")
	fake.deleted = []string{"/app/installations/42"} // by hand, earlier
	out, err := answer("y\n")
	if err != nil || !strings.Contains(out, "\n  https://github.com/settings/apps/testpilot-acme/advanced\n") {
		t.Errorf("got %v and\n%s", err, out)
	}

	// A pool's scale set goes before the App that can delete it. Those of
	// other hosts and programs stay, whatever their names. Testpilot Cloud
	// names its own testpilot, or testpilot and a hyphen and its name, with
	// no dot, so this host's pool could never be taken for one.
	answer, _ = fakeHost(t)
	fake = connect(t, "acme")
	ours := "testpilot-" + hostName() + ".linux"
	fake.sets = map[string]*fakeSet{ours: {id: 3, labels: []label{{"self-hosted", "System"}, {hostName(), "System"}, {"linux", "System"}}}, ours + "-check": {id: 4}, "testpilot-srv-b.linux": {id: 5}, "linux": {id: 6},
		"testpilot": {id: 7}, "testpilot-" + hostName() + "-linux": {id: 8}}
	os.WriteFile("etc/pools/linux.env", []byte("POOL=linux\nGITHUB_SCALE_SET=on\n"), 0o600)
	os.WriteFile("etc/pools/vm.env", []byte("POOL=vm\nLABELS=vm\n"), 0o600)
	// GitHub fails at first, and then the App and its key must stay.
	var down atomic.Bool
	down.Store(true)
	fake.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "DELETE" && down.Load() {
			http.Error(w, "try later", http.StatusServiceUnavailable)
		}
		return r.Method == "DELETE" && down.Load()
	}
	out, err = answer("y\n")
	if err == nil || !strings.Contains(err.Error(), "testpilot remove can be run again") || strings.Contains(out, "Removing the App") || len(fake.sets) != 6 || left() != wholeHost {
		t.Errorf("got %v, GitHub has %d scale sets, the host has %q, and\n%s", err, len(fake.sets), left(), out)
	}
	down.Store(false)
	out, err = answer("y\n")
	gone := []string{"/tenant/_apis/runtime/runnerscalesets/3", "/app/installations/42"}
	if err != nil || !strings.Contains(out, "    the runner scale set "+ours+" on GitHub\n    the service") || !slices.Equal(fake.deleted, gone) || len(fake.sets) != 5 || left() != "" {
		t.Errorf("got %v, GitHub deleted %v and kept %d scale sets, and\n%s", err, fake.deleted, len(fake.sets), out)
	}

	// Another service has no App to remove.
	answer, _ = fakeHost(t)
	fake = connect(t, "acme")
	f, _ := os.OpenFile("etc/host.env", os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("SERVICE=" + writeScript(t, "exit 1", "") + "\n")
	f.Close()
	out, err = answer("y\n")
	if err != nil || strings.Contains(out, "GitHub") || len(fake.deleted) != 0 || left() != "" {
		t.Errorf("got %v, GitHub deleted %v, and\n%s", err, fake.deleted, out)
	}

	// GitHub's refusal is reported, and everything else still goes.
	answer, _ = fakeHost(t)
	connect(t, "acme")
	f, _ = os.OpenFile("etc/host.env", os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("GITHUB_INSTALLATION_ID=7\n")
	f.Close()
	out, err = answer("y\n")
	if err == nil || !strings.Contains(err.Error(), "GitHub did not remove the App's installation") || left() != "" {
		t.Errorf("got %v and\n%s", err, out)
	}
	if !strings.Contains(out, "/organizations/acme/settings/apps/testpilot-acme/advanced") {
		t.Errorf("it did not say where to delete the App\n%s", out)
	}
}

// A service script is asked what the host left at its service, once the
// pools have stopped and before the script is removed.
func TestRemoveAsksTheService(t *testing.T) {
	answer, _ := fakeHost(t)
	script := writeScript(t, `[ "$1" = left ] || exit 2
		stopped=no
		while read -r line; do case $line in "systemctl disable"*) stopped=yes ;; esac; done <"$PATH/calls"
		echo "Runners of $TESTPILOT_HOST are still listed, pools stopped $stopped, $SERVICE_TOKEN."`, "")
	os.WriteFile("etc/host.env", []byte("SERVICE="+script+"\nSERVICE_TOKEN=s3cret\n"), 0o600)
	out, err := answer("y\n")
	want := "\n\nRunners of " + hostName() + " are still listed, pools stopped yes, s3cret.\nTestpilot is removed.\n"
	if err != nil || !strings.HasSuffix(out, want) || left() != "" || strings.Contains(out, "Removing .") {
		t.Errorf("got %v and\n%s\nwant it to end with%s", err, out, want)
	}
}
