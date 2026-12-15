package main

import (
	"os"
	"strings"
	"testing"
)

// No job that signs keeps the checkout's token on disk beside the signing
// tools, and nothing that signs or builds a release takes a cache that
// another run could have written. The draft's address is not printed.
func TestSigningKeepsNoTokenNorCache(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	checkout := "- uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1\n"
	kept := checkout + "        with:\n          persist-credentials: false\n"
	sign, release := read(".github/workflows/cloud-sign.yml"), read(".github/workflows/release.yml")
	if n := strings.Count(sign, checkout); n != 3 || strings.Count(sign, kept) != n {
		t.Errorf("cloud-sign.yml has %d checkouts, and %d keep no token", n, strings.Count(sign, kept))
	}
	// The build's own checkout is the first, and every one after it is in a
	// job that signs.
	if n := strings.Count(release, checkout); n != 4 || strings.Count(release, kept) != 3 || strings.Index(release, kept) < strings.Index(release, "\n  windows:") {
		t.Errorf("release.yml's jobs that sign keep a checkout's token")
	}
	if !strings.Contains(release, "check-latest: true\n          # A cache that a run on main wrote is not built from.\n          cache: false\n") {
		t.Error("release.yml builds from a cache")
	}
	if !strings.Contains(read(".github/actions/sign-windows/action.yml"), "cache-dependencies: false\n") {
		t.Error("sign-windows takes its tools from a cache")
	}
	if !strings.Contains(sign, `--notes "$made" >/dev/null`) {
		t.Error("the draft's address is printed")
	}
	for _, job := range []string{"\n  windows:", "\n  macos:"} {
		at := strings.Index(release, job)
		if at < 0 || !strings.Contains(release[at:at+200], "permissions:\n      contents: read\n") {
			t.Errorf("release.yml's%s cannot read the repository it checks out", job)
		}
	}
}

// The Windows signing refuses a program unless it carries the usage of the
// profile and chains to the root that Testpilot Cloud's get.ps1 requires,
// both read from the signer of the public v1.0.0-rc.1.
func TestSignWindowsPins(t *testing.T) {
	b, _ := os.ReadFile("../.github/actions/sign-windows/action.yml")
	for _, want := range []string{
		"$usage = '1.3.6.1.4.1.311.97.37953757.883866222.72522436.85982271'",
		"$root = 'F40042E2E5F7E8EF8189FED15519AECE42C3BFA2'",
		"-or $c.EnhancedKeyUsageList.ObjectId -notcontains $usage -or $top -ne $root -or $name -ne 'Alex Gaetano Padula') {",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("sign-windows does not have %s", want)
		}
	}
}
