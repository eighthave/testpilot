package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
"api repos/testpilot-ci/testpilot/releases") [ "$GH_TOKEN" = own ] && [ "$3 $4 $5" = '--paginate --jq [.[] | select(.tag_name == "cloud-v1.0.0")] | length' ] || exit 1
  [ -f ` + draft + `/lookup-fails ] && exit 1
  if [ -f ` + draft + `/count ]; then cat ` + draft + `/count; elif [ -f ` + draft + `/notes ]; then echo 1; else echo 0; fi ;;
"release view") [ "$GH_TOKEN" = own ] && [ -f ` + draft + `/notes ] && cat ` + draft + `/notes ;;
"release create") [ "$GH_TOKEN" = own ] && [ "$*" = "release create cloud-v1.0.0 --draft --verify-tag --title cloud-v1.0.0 --notes Signed for the tag object abc." ] && touch ` + draft + `/made && echo https://github.com/testpilot-ci/testpilot/releases/tag/untagged-x ;;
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
// jobs after it, and only one sum, of an annotated tag. It makes a draft
// that names the tag, keeps one that names it and refuses any other
// release of that name.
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
			_, made := os.Stat(filepath.Join(dir, "made"))
			if strings.HasPrefix(c.says, "sum=") != (err == nil) || !strings.Contains(out+string(given), c.says) || (made == nil) != (err == nil) || strings.Contains(out, "untagged") {
				t.Errorf("it said %q and gave %q, %v", out, given, err)
			}
		})
	}
	for _, c := range []struct{ name, notes, says string }{
		{"its own draft", "Signed for the tag object abc.", "sum=" + sum},
		{"a draft of an earlier tag", "Signed for the tag object def.", "There is already a release cloud-v1.0.0 that this tag did not make"},
		{"a draft with no notes", "", "There is already a release cloud-v1.0.0 that this tag did not make"},
		{"a published release", "a published release", "There is already a release cloud-v1.0.0 that this tag did not make"},
		{"two drafts of the name", "Signed for the tag object abc.", "There are 2 releases named cloud-v1.0.0"},
		{"a lookup that fails", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			switch c.name {
			case "two drafts of the name":
				os.WriteFile(filepath.Join(dir, "count"), []byte("1\n1\n"), 0o644)
			case "a lookup that fails":
				os.WriteFile(filepath.Join(dir, "lookup-fails"), nil, 0o644)
			}
			if c.name != "a lookup that fails" {
				os.WriteFile(filepath.Join(dir, "notes"), []byte(c.notes+"\n"), 0o644)
			}
			fakeGH(t, filepath.Join(dir, "bin"), "tag", sum, dir, dir)
			out, err := script(t, dir, filepath.Join(dir, "bin"), text, "GH_TOKEN=own", "GH_REPO=testpilot-ci/testpilot", "TAG=cloud-v1.0.0")
			given, _ := os.ReadFile(filepath.Join(dir, "output"))
			_, made := os.Stat(filepath.Join(dir, "made"))
			if strings.HasPrefix(c.says, "sum=") != (err == nil) || !strings.Contains(out+string(given), c.says) || made == nil {
				t.Errorf("it said %q and gave %q, %v, made %v", out, given, err, made == nil)
			}
		})
	}
}

// fetch-handed keeps only what the sum that the draft job read stands for,
// with sha256sum as on Linux and Windows, and with shasum alone as on
// macOS, whose sha256sum reads no list. With neither it keeps nothing. The
// hand-overs are those that the review of December 14 crafted.
func TestFetchHanded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	text := runOf(t, "../.github/actions/fetch-handed/action.yml", "Fetch and check")
	honest := map[string]string{"testpilot-cloud-linux-amd64": "amd64 program", "testpilot-cloud-linux-arm64": "arm64 program", "testpilot-cloud-windows-amd64.exe": "windows program"}
	linux := "testpilot-cloud-linux-amd64 testpilot-cloud-linux-arm64"
	sumsOf := func(files map[string]string) string {
		var sums string
		for _, n := range []string{"testpilot-cloud-linux-amd64", "testpilot-cloud-linux-arm64", "testpilot-cloud-windows-amd64.exe"} {
			sums += sumOf(files[n]) + "  " + n + "\n"
		}
		return sums
	}
	honestSums := sumOf(sumsOf(honest))
	type handOver struct {
		files map[string]string // by name, with checksums.txt among them
		sum   string            // that the tag names
	}
	made := func(change func(h *handOver)) handOver {
		h := handOver{files: map[string]string{"checksums.txt": sumsOf(honest)}, sum: honestSums}
		for n, b := range honest {
			h.files[n] = b
		}
		if change != nil {
			change(&h)
		}
		return h
	}
	cases := []struct {
		name, names string
		h           handOver
		planted     bool // the folder to fill is there already
		says        string
	}{
		{"the honest hand-over", linux, made(nil), false, ""},
		{"a seventh file that checksums.txt does not name", linux, made(func(h *handOver) { h.files["testpilot-cloud-linux-evil"] = "evil" }), false, ""},
		{"a program replaced", linux, made(func(h *handOver) { h.files["testpilot-cloud-linux-arm64"] = "evil" }), false, "testpilot-cloud-linux-arm64 is not the one in checksums.txt"},
		{"a program and checksums.txt replaced", linux, made(func(h *handOver) {
			h.files["testpilot-cloud-linux-arm64"] = "evil"
			h.files["checksums.txt"] = sumsOf(h.files)
		}), false, "checksums.txt is not the one that cloud-v1.0.0 names"},
		{"two lines for one name", linux, made(func(h *handOver) {
			h.files["checksums.txt"] += sumOf("evil") + "  testpilot-cloud-linux-arm64\n"
			h.sum = sumOf(h.files["checksums.txt"])
		}), false, "checksums.txt has not one line for testpilot-cloud-linux-arm64"},
		{"a name that matches only through a dot", "testpilot-cloud-windows-amd64.exe", made(func(h *handOver) {
			h.files["testpilot-cloud-windows-amd64Xexe"] = "windows program"
			h.files["testpilot-cloud-windows-amd64.exe"] = "evil"
			h.files["checksums.txt"] = sumOf("windows program") + "  testpilot-cloud-windows-amd64Xexe\n"
			h.sum = sumOf(h.files["checksums.txt"])
		}), false, "checksums.txt has not one line for testpilot-cloud-windows-amd64.exe"},
		{"the folder to fill is there", linux, made(nil), true, "File exists"},
		{"no checksums.txt", linux, made(func(h *handOver) { delete(h.files, "checksums.txt") }), false, "checksums.txt is not the one that cloud-v1.0.0 names"},
		{"no sum", linux, made(func(h *handOver) { h.sum = "" }), false, "is not one sha256"},
		{"a sum in capitals", linux, made(func(h *handOver) { h.sum = strings.ToUpper(h.sum) }), false, "is not one sha256"},
		{"another sum", linux, made(func(h *handOver) { h.sum = sumOf("other") }), false, "checksums.txt is not the one that cloud-v1.0.0 names"},
	}
	// tools is a folder of the programs the script needs, but sha256sum
	// where that is to be missing, and shasum too where both are.
	tools := func(t *testing.T, without ...string) string {
		bin := t.TempDir()
		for _, tool := range []string{"bash", "awk", "cut", "wc", "tr", "mkdir", "mv", "ls", "grep", "cat", "cp", "sha256sum", "shasum", "perl"} {
			if at, err := exec.LookPath(tool); err == nil && !slices.Contains(without, tool) {
				os.Symlink(at, filepath.Join(bin, tool))
			}
		}
		return bin
	}
	for _, form := range []struct {
		name    string
		without []string
	}{{"sha256sum", nil}, {"shasum", []string{"sha256sum"}}, {"neither", []string{"sha256sum", "shasum"}}} {
		if _, err := exec.LookPath(form.name); err != nil && form.name != "neither" {
			t.Logf("no %s here, so its form is not run", form.name)
			continue
		}
		for _, c := range cases {
			t.Run(form.name+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				from := filepath.Join(dir, "from")
				os.MkdirAll(from, 0o755)
				for n, b := range c.h.files {
					os.WriteFile(filepath.Join(from, n), []byte(b), 0o644)
				}
				if c.planted {
					os.MkdirAll(filepath.Join(dir, "final"), 0o755)
					os.WriteFile(filepath.Join(dir, "final", "planted.exe"), nil, 0o644)
				}
				bin := tools(t, form.without...)
				fakeGH(t, bin, "tag", c.h.sum, from, dir)
				cmd := exec.Command(filepath.Join(bin, "bash"), "--noprofile", "--norc", "-eo", "pipefail", "-c", text)
				cmd.Dir = dir
				// GitHub's Windows names its folder so, and sha256sum puts a
				// backslash before the sum of a file whose path has one.
				temp := filepath.Join(t.TempDir(), `D:\a\_temp`)
				if err := os.Mkdir(temp, 0o700); err != nil {
					t.Fatal(err)
				}
				cmd.Env = []string{"PATH=" + bin, "RUNNER_TEMP=" + temp, "NAMES=" + c.names, "TO=final", "HANDED=handed", "TAG=cloud-v1.0.0", "SUM=" + c.h.sum}
				b, err := cmd.CombinedOutput()
				out := string(b)
				kept, _ := os.ReadDir(filepath.Join(dir, "final"))
				// With no tool, every hand-over is refused, at checksums.txt
				// if not before.
				says := c.says
				if form.name == "neither" && !c.planted && says != "is not one sha256" {
					says = "checksums.txt is not the one that cloud-v1.0.0 names"
				}
				if says == "" && (err != nil || len(kept) != 2 || !strings.Contains(out, "testpilot-cloud-linux-amd64 13 bytes, sha256 "+sumOf("amd64 program")) || strings.Contains(out, "program\n")) ||
					says != "" && (err == nil || !strings.Contains(out, says) || len(kept) > 1) {
					t.Errorf("it said %q, %v, and kept %d", out, err, len(kept))
				}
			})
		}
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
