package main

import (
	"slices"
	"strings"
	"testing"
)

func TestParseUIArgsAndLoopbackForwardSpec(t *testing.T) {
	opts, err := parseUIArgs(nil)
	if err != nil || opts.LocalPort != 3001 || opts.Status || opts.Stop {
		t.Fatalf("default parseUIArgs: %+v %v", opts, err)
	}
	opts, err = parseUIArgs([]string{"--port", "13001"})
	if err != nil || opts.LocalPort != 13001 {
		t.Fatalf("custom port parseUIArgs: %+v %v", opts, err)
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
	for _, forbidden := range []string{"-R", "-D", "0.0.0.0", "ForwardAgent=yes"} {
		if slices.Contains(args, forbidden) {
			t.Fatalf("forbidden SSH option %q found in %v", forbidden, args)
		}
	}
	if !strings.Contains(webWorkbenchEnsureScript, "0\\.0\\.0\\.0") || !strings.Contains(webWorkbenchEnsureScript, "127.0.0.1:3001") {
		t.Fatal("ensure script must verify loopback-only binding on port 3001")
	}
}
