package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseUIArgsAndLoopbackForwardSpec(t *testing.T) {
	opts, err := parseUIArgs(nil)
	if err != nil || opts.LocalPort != 3001 || opts.Status || opts.Stop {
		t.Fatalf("default parseUIArgs: %+v %v", opts, err)
	}
	opts, err = parseUIArgs([]string{"--port", "13001", "--project", "/tmp/proj"})
	if err != nil || opts.LocalPort != 13001 || opts.Project != "/tmp/proj" {
		t.Fatalf("custom flags parseUIArgs: %+v %v", opts, err)
	}
	if _, err := parseUIArgs([]string{"--port", "80"}); err == nil {
		t.Fatal("privileged port must be rejected")
	}
	if _, err := parseUIArgs([]string{"--status", "--stop"}); err == nil {
		t.Fatal("conflicting --status and --stop must fail")
	}

	spec := uiLocalForwardSpec(13001)
	if spec != "127.0.0.1:13001:127.0.0.1:3001" {
		t.Fatalf("unexpected local forward spec: %q", spec)
	}
	args := buildGuestSSHArgs("/tmp/ssh.config", spec, "lima-test")
	if !slices.Contains(args, "-L") || !slices.Contains(args, spec) || !slices.Contains(args, "ExitOnForwardFailure=yes") {
		t.Fatalf("expected strict local forward args, got: %v", args)
	}
	for _, forbidden := range []string{"-q", "-R", "-D", "0.0.0.0", "ForwardAgent=yes"} {
		if slices.Contains(args, forbidden) {
			t.Fatalf("forbidden SSH option %q found in %v", forbidden, args)
		}
	}
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(webWorkbenchEnsureScript)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("webWorkbenchEnsureScript syntax error: %v\n%s", err, out)
	}
}

func TestWebWorkbenchEnsureScriptRejectsNonLoopbackAndStopFailure(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	// Stub ss returning a non-loopback LAN listener alongside 127.0.0.1:3001.
	ssStub := "#!/bin/sh\necho 'LISTEN 0 128 127.0.0.1:3001 0.0.0.0:*'\necho 'LISTEN 0 128 192.168.5.15:3001 0.0.0.0:*'\n"
	if err := os.WriteFile(filepath.Join(binDir, "ss"), []byte(ssStub), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "systemctl"), []byte("#!/bin/sh\necho active\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "sudo"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	lanCmd := exec.Command("bash", "-s", "--", "no-start")
	lanCmd.Stdin = strings.NewReader(webWorkbenchEnsureScript)
	lanCmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin"}
	lanCmd.Stderr = &stderr
	if err := lanCmd.Run(); err == nil {
		t.Fatal("non-loopback guest IP listener on 3001 must be rejected")
	}
	if !strings.Contains(stderr.String(), "non-loopback") {
		t.Fatalf("expected non-loopback refusal message, got: %s", stderr.String())
	}

	// Stop failure must return non-zero.
	if err := os.WriteFile(filepath.Join(binDir, "sudo"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	stopCmd := exec.Command("bash", "-s", "--", "stop")
	stopCmd.Stdin = strings.NewReader(webWorkbenchEnsureScript)
	stopCmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin"}
	if err := stopCmd.Run(); err == nil {
		t.Fatal("failing systemctl stop must return non-zero")
	}
}
