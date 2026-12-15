package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runOf is the script of the step of an action that has the name given, as
// GitHub runs it.
func runOf(t *testing.T, action, step string) string {
	b, err := os.ReadFile(action)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "- name: "+step+"\n")
	_, rest, ok2 := strings.Cut(rest, "run: |\n")
	if !ok || !ok2 {
		t.Fatalf("%s has no step %s with a script", action, step)
	}
	var lines []string
	for _, l := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(l, "        ") && l != "" {
			break
		}
		lines = append(lines, strings.TrimPrefix(l, "        "))
	}
	return strings.Join(lines, "\n")
}

// fetch-handed keeps only what the annotated tag's sum stands for. A fake gh
// is GitHub: the tag and its message with the token of the run, and the
// hand-over with the token that may read it alone.
func TestFetchHanded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	script := runOf(t, "../.github/actions/fetch-handed/action.yml", "Fetch and check")
	sum := func(b string) string { s := sha256.Sum256([]byte(b)); return hex.EncodeToString(s[:]) }
	handed := map[string]string{"testpilot-cloud-linux-amd64": "amd64 program", "testpilot-cloud-linux-arm64": "arm64 program", "testpilot-cloud-darwin-arm64": "mac program"}
	var sums string
	for _, n := range []string{"testpilot-cloud-darwin-arm64", "testpilot-cloud-linux-amd64", "testpilot-cloud-linux-arm64"} {
		sums += sum(handed[n]) + "  " + n + "\n"
	}
	run := func(t *testing.T, kind, message string, change func(dir string)) (string, string, error) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
		os.MkdirAll(from, 0o755)
		os.MkdirAll(filepath.Join(dir, "temp"), 0o755)
		for n, b := range handed {
			os.WriteFile(filepath.Join(from, n), []byte(b), 0o644)
		}
		os.WriteFile(filepath.Join(from, "checksums.txt"), []byte(sums), 0o644)
		if change != nil {
			change(from)
		}
		gh := `#!/bin/bash
case "$1 $2" in
"api repos/testpilot-ci/testpilot/git/ref/tags/cloud-v1.0.0") [ "$GH_TOKEN" = own ] && echo "` + kind + ` abc" ;;
"api repos/testpilot-ci/testpilot/git/tags/abc") [ "$GH_TOKEN" = own ] && printf '%s\n' "` + message + `" ;;
"release download")
  [ "$GH_TOKEN" = handed ] && [ "$3 $4 $5" = "v1.0.0 -R testpilot-ci/cloud-builds" ] || exit 1
  shift 5
  while [ $# -gt 0 ]; do
    case $1 in -D) to=$2 ;; -p) cp "` + from + `/$2" "$to/" ;; esac
    shift 2
  done ;;
*) exit 1 ;;
esac
`
		os.WriteFile(filepath.Join(dir, "bin", "gh"), []byte(gh), 0o755)
		cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"), "NAMES=testpilot-cloud-linux-amd64 testpilot-cloud-linux-arm64",
			"TO=final", "HANDED=handed", "GH_TOKEN=own", "TAG=cloud-v1.0.0", "GITHUB_REPOSITORY=testpilot-ci/testpilot", "RUNNER_TEMP="+filepath.Join(dir, "temp"))
		out, err := cmd.CombinedOutput()
		return string(out), filepath.Join(dir, "final"), err
	}

	out, final, err := run(t, "tag", sum(sums), nil)
	got, _ := os.ReadDir(final)
	if err != nil || len(got) != 2 || !strings.Contains(out, "testpilot-cloud-linux-amd64 13 bytes, sha256 "+sum("amd64 program")) || strings.Contains(out, "program\n") {
		t.Errorf("the hand-over that the tag names was not kept as it should be: %v, %d files\n%s", err, len(got), out)
	}
	for _, c := range []struct {
		name, kind, message string
		change              func(string)
		says                string
	}{
		{"a tag with no message", "commit", sum(sums), nil, "is not an annotated tag"},
		{"a message that is no sum", "tag", "sign this", nil, "is not one sha256"},
		{"other sums", "tag", sum("other"), nil, "checksums.txt is not the one that cloud-v1.0.0 names"},
		{"a program changed", "tag", sum(sums), func(d string) { os.WriteFile(filepath.Join(d, "testpilot-cloud-linux-arm64"), []byte("other"), 0o644) }, "testpilot-cloud-linux-arm64 is not the one in checksums.txt"},
		{"a program not in the sums", "tag", sum(sums[:strings.LastIndex(sums[:len(sums)-1], "\n")+1]), func(d string) {
			b, _ := os.ReadFile(filepath.Join(d, "checksums.txt"))
			os.WriteFile(filepath.Join(d, "checksums.txt"), b[:strings.LastIndex(string(b[:len(b)-1]), "\n")+1], 0o644)
		}, "checksums.txt has no line for testpilot-cloud-linux-arm64"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, final, err := run(t, c.kind, c.message, c.change)
			if kept, _ := os.ReadDir(final); err == nil || !strings.Contains(out, c.says) || len(kept) > 1 {
				t.Errorf("it said %q, %v, and kept %d", out, err, len(kept))
			}
		})
	}
}
