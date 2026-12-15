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

// runOf is the script of the step that has the name given, in a workflow or
// an action, as GitHub runs it.
func runOf(t *testing.T, file, step string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "- name: "+step+"\n")
	head, rest, ok2 := strings.Cut(rest, "run: |\n")
	if !ok || !ok2 {
		t.Fatalf("%s has no step %s with a script", file, step)
	}
	indent := strings.Repeat(" ", len(head)-len(strings.TrimRight(head, " "))+2)
	var lines []string
	for _, l := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(l, indent) && l != "" {
			break
		}
		lines = append(lines, strings.TrimPrefix(l, indent))
	}
	return strings.Join(lines, "\n")
}

func sumOf(b string) string { s := sha256.Sum256([]byte(b)); return hex.EncodeToString(s[:]) }

// script runs a step's script in dir as GitHub does, with bash -eo pipefail,
// a PATH that begins with bin, and the environment given.
func script(t *testing.T, dir, bin, text string, env ...string) (string, error) {
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", text)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + t.TempDir(), "GITHUB_OUTPUT=" + filepath.Join(dir, "output")}, env...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// fakeGH writes a gh into bin that is GitHub for these tests. The tag ref
// says kind and object abc, the tag's message is message, the hand-over is
// the folder handed, read with the token handed alone, and the draft is the
// folder draft, read and written with the run's own token.
func fakeGH(t *testing.T, bin, kind, message, handed, draft string) {
	os.MkdirAll(bin, 0o755)
	gh := `#!/bin/bash
case "$1 $2" in
"api repos/testpilot-ci/testpilot/git/ref/tags/cloud-v1.0.0") [ "$GH_TOKEN" = own ] && echo "` + kind + ` abc" ;;
"api repos/testpilot-ci/testpilot/git/tags/abc") [ "$GH_TOKEN" = own ] && printf '%s\n' "` + message + `" ;;
"release view") exit 1 ;;
"release create") echo https://github.com/testpilot-ci/testpilot/releases/tag/untagged-x ;;
"release download")
  tag=$3; shift 3
  if [ "$1 $2" = "-R testpilot-ci/cloud-builds" ]; then
    [ "$GH_TOKEN" = handed ] && [ "$tag" = v1.0.0 ] || exit 1
    from=` + handed + `; shift 2
  else
    [ "$GH_TOKEN" = own ] || exit 1
    from=` + draft + `
  fi
  pats=()
  while [ $# -gt 0 ]; do
    case $1 in -D) to=$2 ;; -p) pats+=("$2") ;; esac
    shift 2
  done
  n=0
  for f in "$from"/*; do b=${f##*/}; for p in "${pats[@]}"; do case $b in $p) cp "$f" "$to/"; n=$((n+1)); break ;; esac; done; done
  [ $n -gt 0 ] ;;
*) exit 1 ;;
esac
`
	os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755)
}

// The draft job reads the tag once, and gives the sum in its message to the
// jobs after it, and only one sum, of an annotated tag.
func TestDraftReadsTheTag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	text := runOf(t, "../.github/workflows/cloud-sign.yml", "Make the draft")
	sum := sumOf("sums")
	for _, c := range []struct{ name, kind, message, says string }{
		{"an annotated tag", "tag", sum, "sum=" + sum},
		{"blank space around the sum", "tag", "\n  " + sum + "  \n", "sum=" + sum},
		{"a lightweight tag", "commit", sum, "cloud-v1.0.0 is not an annotated tag"},
		{"words after the sum", "tag", sum + " and more", "is not one sha256"},
		{"two sums", "tag", sum + "\n" + sum, "is not one sha256"},
		{"a signed tag's message", "tag", sum + "\n-----BEGIN PGP SIGNATURE-----\nabc\n-----END PGP SIGNATURE-----", "is not one sha256"},
		{"capitals", "tag", strings.ToUpper(sum), "is not one sha256"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeGH(t, filepath.Join(dir, "bin"), c.kind, c.message, dir, dir)
			out, err := script(t, dir, filepath.Join(dir, "bin"), text, "GH_TOKEN=own", "GH_REPO=testpilot-ci/testpilot", "TAG=cloud-v1.0.0")
			given, _ := os.ReadFile(filepath.Join(dir, "output"))
			if strings.HasPrefix(c.says, "sum=") != (err == nil) || !strings.Contains(out+string(given), c.says) {
				t.Errorf("it said %q and gave %q, %v", out, given, err)
			}
		})
	}
}

// fetch-handed keeps only what the sum that the draft job read stands for.
func TestFetchHanded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	text := runOf(t, "../.github/actions/fetch-handed/action.yml", "Fetch and check")
	handed := map[string]string{"testpilot-cloud-linux-amd64": "amd64 program", "testpilot-cloud-linux-arm64": "arm64 program", "testpilot-cloud-darwin-arm64": "mac program"}
	var sums string
	for _, n := range []string{"testpilot-cloud-darwin-arm64", "testpilot-cloud-linux-amd64", "testpilot-cloud-linux-arm64"} {
		sums += sumOf(handed[n]) + "  " + n + "\n"
	}
	run := func(t *testing.T, sum string, change func(dir string)) (string, string, error) {
		dir := t.TempDir()
		from := filepath.Join(dir, "from")
		os.MkdirAll(from, 0o755)
		for n, b := range handed {
			os.WriteFile(filepath.Join(from, n), []byte(b), 0o644)
		}
		os.WriteFile(filepath.Join(from, "checksums.txt"), []byte(sums), 0o644)
		if change != nil {
			change(from)
		}
		fakeGH(t, filepath.Join(dir, "bin"), "tag", sum, from, dir)
		out, err := script(t, dir, filepath.Join(dir, "bin"), text, "NAMES=testpilot-cloud-linux-amd64 testpilot-cloud-linux-arm64",
			"TO=final", "HANDED=handed", "TAG=cloud-v1.0.0", "SUM="+sum)
		return out, filepath.Join(dir, "final"), err
	}

	out, final, err := run(t, sumOf(sums), nil)
	got, _ := os.ReadDir(final)
	if err != nil || len(got) != 2 || !strings.Contains(out, "testpilot-cloud-linux-amd64 13 bytes, sha256 "+sumOf("amd64 program")) || strings.Contains(out, "program\n") {
		t.Errorf("the hand-over that the tag names was not kept as it should be: %v, %d files\n%s", err, len(got), out)
	}
	for _, c := range []struct {
		name, sum string
		change    func(string)
		says      string
	}{
		{"no sum", "", nil, "is not one sha256"},
		{"other sums", sumOf("other"), nil, "checksums.txt is not the one that cloud-v1.0.0 names"},
		{"a program changed", sumOf(sums), func(d string) { os.WriteFile(filepath.Join(d, "testpilot-cloud-linux-arm64"), []byte("other"), 0o644) }, "testpilot-cloud-linux-arm64 is not the one in checksums.txt"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, final, err := run(t, c.sum, c.change)
			if kept, _ := os.ReadDir(final); err == nil || !strings.Contains(out, c.says) || len(kept) > 1 {
				t.Errorf("it said %q, %v, and kept %d", out, err, len(kept))
			}
		})
	}
}

// publish signs the sums of the four signed programs only if each in the
// draft is the one that windows or macos of this run signed and gave the
// sum of. A program put in the draft meanwhile is refused.
func TestPublishTakesWhatWasSigned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	text := runOf(t, "../.github/workflows/cloud-sign.yml", "Write the sums of all six")
	names := []string{"testpilot-cloud-windows-amd64.exe", "testpilot-cloud-windows-arm64.exe", "testpilot-cloud-darwin-amd64", "testpilot-cloud-darwin-arm64"}
	var signed string
	for _, n := range names {
		signed += sumOf("signed "+n) + "  " + n + "\n"
	}
	run := func(t *testing.T, signed string, change func(draft string)) (string, string, error) {
		dir := t.TempDir()
		draft := filepath.Join(dir, "draft")
		os.MkdirAll(draft, 0o755)
		os.MkdirAll(filepath.Join(dir, "final"), 0o755)
		for _, n := range names {
			os.WriteFile(filepath.Join(draft, n), []byte("signed "+n), 0o644)
		}
		for _, n := range []string{"testpilot-cloud-linux-amd64", "testpilot-cloud-linux-arm64"} {
			os.WriteFile(filepath.Join(dir, "final", n), []byte(n), 0o644)
		}
		if change != nil {
			change(draft)
		}
		fakeGH(t, filepath.Join(dir, "bin"), "tag", "", dir, draft)
		out, err := script(t, dir, filepath.Join(dir, "bin"), text, "GH_TOKEN=own", "TAG=cloud-v1.0.0", "SIGNED="+signed)
		sums, _ := os.ReadFile(filepath.Join(dir, "final", "checksums.txt"))
		return out, string(sums), err
	}
	out, sums, err := run(t, signed, nil)
	if err != nil || strings.Count(sums, "\n") != 6 || !strings.Contains(sums, sumOf("signed testpilot-cloud-darwin-arm64")+"  testpilot-cloud-darwin-arm64\n") {
		t.Errorf("what this run signed was not taken: %v %q\n%s", err, sums, out)
	}
	for _, c := range []struct {
		name   string
		signed string
		change func(string)
		says   string
	}{
		{"a program replaced in the draft", signed, func(d string) { os.WriteFile(filepath.Join(d, "testpilot-cloud-darwin-arm64"), []byte("other"), 0o644) }, "testpilot-cloud-darwin-arm64 in the draft is not the one that this run signed"},
		{"a job that gave no sums", strings.Join(strings.Split(signed, "\n")[:2], "\n"), nil, "testpilot-cloud-darwin-amd64 in the draft is not the one that this run signed"},
		{"a program missing", signed, func(d string) { os.Remove(filepath.Join(d, "testpilot-cloud-windows-arm64.exe")) }, "The draft has not the four signed programs"},
		{"two sums for one name", signed + sumOf("other") + "  testpilot-cloud-darwin-arm64\n", nil, "testpilot-cloud-darwin-arm64 in the draft is not the one that this run signed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, sums, err := run(t, c.signed, c.change)
			if err == nil || !strings.Contains(out, c.says) || sums != "" {
				t.Errorf("it said %q, %v, and wrote %q", out, err, sums)
			}
		})
	}
}
