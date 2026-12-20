package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePruneArgsAndScriptSafety(t *testing.T) {
	opts, err := parsePruneArgs(nil)
	if err != nil || opts.DryRun || opts.Containers || opts.Volumes || opts.Logs || opts.Help {
		t.Fatalf("default parsePruneArgs: %+v %v", opts, err)
	}
	opts, err = parsePruneArgs([]string{"--dry-run", "--containers", "--volumes", "--logs"})
	if err != nil || !opts.DryRun || !opts.Containers || !opts.Volumes || !opts.Logs {
		t.Fatalf("flags parsePruneArgs: %+v %v", opts, err)
	}
	helpOpts, err := parsePruneArgs([]string{"--help"})
	if err != nil || !helpOpts.Help {
		t.Fatalf("--help must succeed with Help=true: %+v %v", helpOpts, err)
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

func TestGuestPruneScriptDefaultsPreserveContainersAndPropagateFailures(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	homeDir := filepath.Join(tmp, "home")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeDir, 0755); err != nil {
		t.Fatal(err)
	}
	sudoLog := filepath.Join(tmp, "sudo.log")
	sudoStub := "#!/bin/sh\necho \"$*\" >> " + sudoLog + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "sudo"), []byte(sudoStub), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "df"), []byte("#!/bin/sh\necho ok\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "journalctl"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "fstrim"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// Default run must NOT invoke container prune, volume prune, or log vacuum.
	run := exec.Command("bash", "-s", "--", "0", "0", "0", "0")
	run.Stdin = strings.NewReader(guestPruneScript)
	run.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin", "HOME=" + homeDir}
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("default dry sandbox prune failed: %v\n%s", err, out)
	}
	calls, _ := os.ReadFile(sudoLog)
	if strings.Contains(string(calls), "journalctl") || strings.Contains(string(calls), "/var/log") {
		t.Fatalf("default prune must preserve logs, got sudo calls:\n%s", calls)
	}
	if strings.Contains(string(calls), "container prune") || strings.Contains(string(calls), "volume prune") {
		t.Fatalf("default prune must preserve containers/volumes, got sudo calls:\n%s", calls)
	}

	// Failing sudo stub must produce non-zero exit code (no more swallowed errors).
	if err := os.WriteFile(filepath.Join(binDir, "sudo"), []byte("#!/bin/sh\nexit 17\n"), 0755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	failCmd := exec.Command("bash", "-s", "--", "0", "0", "0", "0")
	failCmd.Stdin = strings.NewReader(guestPruneScript)
	failCmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin", "HOME=" + homeDir}
	failCmd.Stdout = &stdout
	failCmd.Stderr = &stderr
	if err := failCmd.Run(); err == nil {
		t.Fatalf("expected non-zero exit when prune steps fail, stdout:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Failed steps:") {
		t.Fatalf("expected failed steps summary on stderr, got:\n%s", stderr.String())
	}
}
