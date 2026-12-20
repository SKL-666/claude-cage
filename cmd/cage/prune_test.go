package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestParsePruneArgsAndScriptSafety(t *testing.T) {
	opts, err := parsePruneArgs(nil)
	if err != nil || opts.DryRun || opts.Volumes {
		t.Fatalf("default parsePruneArgs: %+v %v", opts, err)
	}
	opts, err = parsePruneArgs([]string{"--dry-run", "--volumes"})
	if err != nil || !opts.DryRun || !opts.Volumes {
		t.Fatalf("flags parsePruneArgs: %+v %v", opts, err)
	}
	if _, err := parsePruneArgs([]string{"--unknown"}); err == nil {
		t.Fatal("unknown flag must fail")
	}

	// Script must be valid bash syntax and never call mktemp (must work at ENOSPC).
	if strings.Contains(guestPruneScript, "mktemp") {
		t.Fatal("guestPruneScript must not write temp files so it works under ENOSPC")
	}
	for _, want := range []string{"docker image prune", "apt-get clean", ".npm/_cacache", ".cache/uv", "journalctl --vacuum-size=50M"} {
		if !strings.Contains(guestPruneScript, want) {
			t.Fatalf("guestPruneScript missing %q", want)
		}
	}
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(guestPruneScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("guestPruneScript syntax error: %v\n%s", err, out)
	}
}
