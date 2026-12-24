package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"github.com/Lee-xeo/Claude-Cage/shared/processid"
)

func TestParseUIArgsAndLoopbackForwardSpec(t *testing.T) {
	opts, err := parseUIArgs(nil)
	if err != nil || opts.LocalPort != 3001 || opts.Status || opts.Stop || opts.NoStart || opts.Restart {
		t.Fatalf("default parseUIArgs: %+v %v", opts, err)
	}
	opts, err = parseUIArgs([]string{"--port", "13001", "--project", "/tmp/proj", "--restart"})
	if err != nil || opts.LocalPort != 13001 || opts.Project != "/tmp/proj" || !opts.Restart {
		t.Fatalf("custom flags parseUIArgs: %+v %v", opts, err)
	}
	if _, err := parseUIArgs([]string{"--port", "80"}); err == nil {
		t.Fatal("privileged port must be rejected")
	}
	for _, bad := range [][]string{
		{"--status", "--stop"},
		{"--status", "--restart"},
		{"--stop", "--restart"},
		{"--no-start", "--restart"},
	} {
		if _, err := parseUIArgs(bad); err == nil {
			t.Fatalf("conflicting flags %v must fail", bad)
		}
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

func TestUIScopeDigestEnsureScriptAndSharedMount(t *testing.T) {
	d1 := uiScopeDigest("/proj/a", []string{"/m2", "/m1"}, []webScopeAncestor{{Mount: "/root", Allow: []string{"/root/b", "/root/a"}}})
	d2 := uiScopeDigest("/proj/a", []string{"/m1", "/m2"}, []webScopeAncestor{{Mount: "/root", Allow: []string{"/root/a", "/root/b"}}})
	d3 := uiScopeDigest("/proj/b", []string{"/m1", "/m2"}, []webScopeAncestor{{Mount: "/root", Allow: []string{"/root/a", "/root/b"}}})
	if d1 != d2 {
		t.Fatalf("uiScopeDigest must be order-independent: %s != %s", d1, d2)
	}
	if d1 == d3 {
		t.Fatalf("uiScopeDigest must change when project changes")
	}

	if !isFatalLocalForwardError("bind [127.0.0.1]:3001: Address already in use") {
		t.Fatal("expected address already in use to be fatal")
	}
	if isFatalLocalForwardError("Connection to guest closed by remote host.") {
		t.Fatal("transient disconnect must not be treated as fatal bind error")
	}

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	runDir := filepath.Join(tmp, "run")
	projA := filepath.Join(tmp, "mnt", "proj-a")
	projB := filepath.Join(tmp, "mnt", "proj-b")
	for _, d := range []string{binDir, runDir, projA, projB} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	realMnt, _ := filepath.EvalSymlinks(filepath.Join(tmp, "mnt"))
	realProjA, _ := filepath.EvalSymlinks(projA)
	realProjB, _ := filepath.EvalSymlinks(projB)

	mountinfoPath := filepath.Join(tmp, "mountinfo")
	validMountinfo := fmt.Sprintf("21 1 0:19 / / rw,relatime - ext4 /dev/vda1 rw\n45 21 0:39 / %s rw,relatime - virtiofs mount0 rw\n", realMnt)
	if err := os.WriteFile(mountinfoPath, []byte(validMountinfo), 0644); err != nil {
		t.Fatal(err)
	}

	scopeA := uiScopeDigest(realProjA, nil, nil)
	scopeB := uiScopeDigest(realProjB, nil, nil)
	logFile := filepath.Join(tmp, "systemctl.log")
	if err := os.WriteFile(filepath.Join(runDir, "active.scope"), []byte(scopeA+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "active.project"), []byte(realProjA+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	script := strings.ReplaceAll(webWorkbenchEnsureScript, "/run/web-workbench", runDir)
	sudoStub := "#!/bin/sh\nexec \"$@\"\n"
	flockStub := `#!/usr/bin/python3
import fcntl, os, subprocess, sys
args = sys.argv[1:]
if len(args) >= 2 and args[0] == "-w":
    args = args[2:]
lock_path, cmd = args[0], args[1:]
fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
os.set_inheritable(fd, False)
fcntl.flock(fd, fcntl.LOCK_EX)
sys.exit(subprocess.call(cmd, close_fds=True))
`
	systemctlStub := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "is-active" ]; then echo active; exit 0; fi
if [ "$1" = "show" ]; then echo 0; exit 0; fi
echo "$*" >> %q
if { [ "$1" = "restart" ] || [ "$1" = "start" ]; } && [ -f %q ]; then
  sed -n 's/.*"scope":"\([^"]*\)".*/\1/p' %q > %q
  sed -n 's/.*"project":"\([^"]*\)".*/\1/p' %q > %q
fi
exit 0
`, logFile, filepath.Join(runDir, "scope.json"), filepath.Join(runDir, "scope.json"), filepath.Join(runDir, "active.scope"), filepath.Join(runDir, "scope.json"), filepath.Join(runDir, "active.project"))

	ssActiveConn := "#!/bin/sh\nif [ \"$1\" = \"-Htan\" ]; then echo 'ESTAB 0 0 127.0.0.1:3001 127.0.0.1:54321'; exit 0; fi\necho 'LISTEN 0 128 127.0.0.1:3001 0.0.0.0:*'\n"
	pythonStub := "#!/bin/sh\necho ready\n"
	for name, body := range map[string]string{
		"sudo":      sudoStub,
		"flock":     flockStub,
		"systemctl": systemctlStub,
		"ss":        ssActiveConn,
		"python3":   pythonStub,
	} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"CAGE_MOUNTINFO_PATH=" + mountinfoPath,
	}

	// 1) Different scope WITH active established connection and NO --restart exits 75 without overwriting scope.json.
	var stderr bytes.Buffer
	conflictCmd := exec.Command("bash", "-s", "--", "start", "")
	conflictCmd.Stdin = strings.NewReader(webScopeSetupScript(realProjB, nil, nil) + script)
	conflictCmd.Env = env
	conflictCmd.Stderr = &stderr
	cErr := conflictCmd.Run()
	if exitErr, ok := cErr.(*exec.ExitError); !ok || exitErr.ExitCode() != 75 {
		t.Fatalf("expected exit 75 on active connection conflict, got %v (%s)", cErr, stderr.String())
	}
	if !strings.Contains(stderr.String(), realProjA) || !strings.Contains(stderr.String(), "--restart") {
		t.Fatalf("expected active project name and --restart hint, got: %s", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(runDir, "scope.json")); !os.IsNotExist(err) {
		t.Fatal("conflict refusal must not write scope.json")
	}

	// 2) Different scope WITHOUT established connections writes scope.json and restarts service.
	ssNoConn := "#!/bin/sh\nif [ \"$1\" = \"-Htan\" ]; then exit 0; fi\necho 'LISTEN 0 128 127.0.0.1:3001 0.0.0.0:*'\n"
	if err := os.WriteFile(filepath.Join(binDir, "ss"), []byte(ssNoConn), 0755); err != nil {
		t.Fatal(err)
	}
	autoCmd := exec.Command("bash", "-s", "--", "start", "")
	autoCmd.Stdin = strings.NewReader(webScopeSetupScript(realProjB, nil, nil) + script)
	autoCmd.Env = env
	if out, err := autoCmd.CombinedOutput(); err != nil {
		t.Fatalf("auto restart on scope mismatch failed: %v\n%s", err, out)
	}
	logBytes, _ := os.ReadFile(logFile)
	if !strings.Contains(string(logBytes), "restart web-workbench.service") {
		t.Fatalf("expected systemctl restart on scope change, got log: %q", string(logBytes))
	}

	// 3) Matching scope skips restart; --no-start succeeds on matching scope and fails (75) on different scope.
	_ = os.WriteFile(logFile, nil, 0600)
	sameCmd := exec.Command("bash", "-s", "--", "start", "")
	sameCmd.Stdin = strings.NewReader(webScopeSetupScript(realProjB, nil, nil) + script)
	sameCmd.Env = env
	if out, err := sameCmd.CombinedOutput(); err != nil {
		t.Fatalf("matching scope failed: %v\n%s", err, out)
	}
	logBytes, _ = os.ReadFile(logFile)
	if strings.Contains(string(logBytes), "restart") {
		t.Fatalf("matching scope must not restart service, got log: %q", string(logBytes))
	}

	noStartOK := exec.Command("bash", "-s", "--", "no-start", "")
	noStartOK.Stdin = strings.NewReader(webScopeSetupScript(realProjB, nil, nil) + script)
	noStartOK.Env = env
	if out, err := noStartOK.CombinedOutput(); err != nil {
		t.Fatalf("no-start with matching scope failed: %v\n%s", err, out)
	}

	noStartMismatch := exec.Command("bash", "-s", "--", "no-start", "")
	noStartMismatch.Stdin = strings.NewReader(webScopeSetupScript(realProjA, nil, nil) + script)
	noStartMismatch.Env = env
	if nsErr := noStartMismatch.Run(); nsErr == nil {
		t.Fatal("no-start with mismatched scope must fail")
	} else if exitErr, ok := nsErr.(*exec.ExitError); !ok || exitErr.ExitCode() != 75 {
		t.Fatalf("expected exit 75 on no-start scope mismatch, got %v", nsErr)
	}

	// 4) Explicit --restart overrides active connection conflict.
	if err := os.WriteFile(filepath.Join(binDir, "ss"), []byte(ssActiveConn), 0755); err != nil {
		t.Fatal(err)
	}
	forceCmd := exec.Command("bash", "-s", "--", "start", "restart")
	forceCmd.Stdin = strings.NewReader(webScopeSetupScript(realProjA, nil, nil) + script)
	forceCmd.Env = env
	if out, err := forceCmd.CombinedOutput(); err != nil {
		t.Fatalf("explicit restart failed: %v\n%s", err, out)
	}
	gotActiveScope, _ := os.ReadFile(filepath.Join(runDir, "active.scope"))
	if strings.TrimSpace(string(gotActiveScope)) != scopeA {
		t.Fatalf("expected active.scope=%s after restart, got %q", scopeA, string(gotActiveScope))
	}
	_ = scopeB

	// 5) Disconnected shared mount (project falling back to guest root ext4) exits 76 in both start and no-start.
	disconnectedMountinfo := "21 1 0:19 / / rw,relatime - ext4 /dev/vda1 rw\n"
	if err := os.WriteFile(mountinfoPath, []byte(disconnectedMountinfo), 0644); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"start", "no-start"} {
		badMountCmd := exec.Command("bash", "-s", "--", m, "")
		badMountCmd.Stdin = strings.NewReader(webScopeSetupScript(realProjA, nil, nil) + script)
		badMountCmd.Env = env
		bErr := badMountCmd.Run()
		if exitErr, ok := bErr.(*exec.ExitError); !ok || exitErr.ExitCode() != 76 {
			t.Fatalf("mode %s with disconnected shared mount got %v, want exit 76", m, bErr)
		}
	}
}

func TestHostUITunnelFlockSingleInstanceReuseConflictAndTakeover(t *testing.T) {
	if os.Getenv("CAGE_TEST_HOLD_UI_FLOCK") == "1" {
		profile := os.Getenv("CAGE_TEST_UI_PROFILE")
		ctx := context.Background()
		f, _, _, err := acquireUITunnelLock(ctx, profile, "scope-a", false, time.Second)
		if err != nil || f == nil {
			os.Exit(2)
		}
		_ = writeUITunnelState(profile, uiTunnelState{
			PID:       os.Getpid(),
			LocalAddr: "127.0.0.1:13001",
			Scope:     "scope-a",
			Project:   "/proj/a",
		})
		_ = os.WriteFile(filepath.Join(profile, "holder.ready"), []byte("1"), 0600)
		sigCh := make(chan os.Signal, 1)
		// Exit cleanly on SIGTERM (releasing flock in kernel).
		time.Sleep(30 * time.Second)
		_ = sigCh
		os.Exit(0)
	}

	profile := t.TempDir()
	startHolder := func() *exec.Cmd {
		t.Helper()
		_ = os.Remove(filepath.Join(profile, "holder.ready"))
		cmd := exec.Command(os.Args[0], "-test.run=^TestHostUITunnelFlockSingleInstanceReuseConflictAndTakeover$")
		cmd.Env = append(os.Environ(),
			"CAGE_TEST_HOLD_UI_FLOCK=1",
			"CAGE_TEST_UI_PROFILE="+profile,
		)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(profile, "holder.ready")); err == nil {
				return cmd
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("holder subprocess did not become ready")
		return nil
	}

	// 1) Same scope without --restart reuses existing tunnel (exitCode=0); different scope returns exitCode=75.
	holder := startHolder()
	fReuse, stReuse, codeReuse, err := acquireUITunnelLock(context.Background(), profile, "scope-a", false, time.Second)
	if err != nil || fReuse != nil || codeReuse != 0 || stReuse == nil || stReuse.LocalAddr != "127.0.0.1:13001" {
		_ = holder.Process.Kill()
		_ = holder.Wait()
		t.Fatalf("expected same-scope reuse (code 0), got f=%v st=%+v code=%d err=%v", fReuse, stReuse, codeReuse, err)
	}
	fConflict, stConflict, codeConflict, err := acquireUITunnelLock(context.Background(), profile, "scope-b", false, time.Second)
	if err != nil || fConflict != nil || codeConflict != 75 || stConflict == nil || stConflict.Project != "/proj/a" {
		_ = holder.Process.Kill()
		_ = holder.Wait()
		t.Fatalf("expected different-scope conflict (code 75), got f=%v st=%+v code=%d err=%v", fConflict, stConflict, codeConflict, err)
	}

	// 2) forceTakeover (--restart / --stop) SIGTERMs live holder and acquires flock cleanly.
	fTake, _, codeTake, err := acquireUITunnelLock(context.Background(), profile, "scope-b", true, 5*time.Second)
	_ = holder.Wait()
	if err != nil || fTake == nil || codeTake != 0 {
		t.Fatalf("forceTakeover failed: f=%v code=%d err=%v", fTake, codeTake, err)
	}
	_ = fTake.Close()

	// 3) SIGKILLed holder releases flock immediately in the kernel and next acquisition reaps any orphaned tunnel child.
	holder2 := startHolder()
	orphanTunnel := exec.Command("sleep", "30")
	if err := orphanTunnel.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = orphanTunnel.Process.Kill(); _ = orphanTunnel.Wait() }()
	_ = writeUITunnelState(profile, uiTunnelState{
		PID:           holder2.Process.Pid,
		TunnelPID:     orphanTunnel.Process.Pid,
		TunnelStarted: processid.StartToken(orphanTunnel.Process.Pid),
		LocalAddr:     "127.0.0.1:13001",
		Scope:         "scope-a",
		Project:       "/proj/a",
	})
	if err := holder2.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder2.Wait()
	fAfterKill, _, codeKill, err := acquireUITunnelLock(context.Background(), profile, "scope-c", false, time.Second)
	if err != nil || fAfterKill == nil || codeKill != 0 {
		t.Fatalf("flock must release immediately after holder SIGKILL: f=%v code=%d err=%v", fAfterKill, codeKill, err)
	}
	_ = fAfterKill.Close()
	_ = orphanTunnel.Wait()
	if host.ProcessExists(orphanTunnel.Process.Pid) {
		t.Fatalf("orphaned tunnel pid=%d survived stale state cleanup", orphanTunnel.Process.Pid)
	}
}

func TestWaitForTunnelReadyAndClassifyTunnelScopeCheck(t *testing.T) {
	done := make(chan error, 1)
	done <- nil
	ready, exited, exitErr := waitForTunnelReady(context.Background(), "127.0.0.1:1", done, &boundedTailBuffer{limit: 1024}, false)
	if ready || !exited || exitErr != nil {
		t.Fatalf("expected (false, true, nil), got (%v, %v, %v)", ready, exited, exitErr)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tail := &boundedTailBuffer{limit: 1024}
	_, _ = tail.Write([]byte("bind: Address already in use\n"))
	openDone := make(chan error, 1)
	ready, exited, _ = waitForTunnelReady(context.Background(), ln.Addr().String(), openDone, tail, false)
	if ready || exited {
		t.Fatalf("fatal bind error must not report ready: ready=%v exited=%v", ready, exited)
	}

	raceDone := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		raceDone <- errors.New("exit status 255")
	}()
	ready, exited, exitErr = waitForTunnelReady(context.Background(), ln.Addr().String(), raceDone, &boundedTailBuffer{limit: 1024}, true)
	if ready || !exited || exitErr == nil {
		t.Fatalf("reconnect exit during confirm window must fail: ready=%v exited=%v err=%v", ready, exited, exitErr)
	}

	if st, _ := classifyTunnelScopeCheck(0, "SCOPE_OK\n"); st != tunnelScopeOK {
		t.Fatalf("expected OK, got %v", st)
	}
	if st, _ := classifyTunnelScopeCheck(0, ""); st != tunnelScopeUnreachable {
		t.Fatalf("empty stdout with exit 0 must NOT be treated as verified OK, got %v", st)
	}
	if st, detail := classifyTunnelScopeCheck(75, "SCOPE_MISMATCH:ensure_exit_76\n"); st != tunnelScopeChanged || detail != "ensure_exit_76" {
		t.Fatalf("expected Changed with detail, got %v %q", st, detail)
	}
	if st, _ := classifyTunnelScopeCheck(255, ""); st != tunnelScopeUnreachable {
		t.Fatalf("expected Unreachable, got %v", st)
	}
	if st, detail := checkGuestTunnelScope(context.Background(), "false", "", "unused", "", ""); st != tunnelScopeChanged || detail != "unknown-scope" {
		t.Fatalf("empty expectedScope must stop reconnect, got %v %q", st, detail)
	}
	script := buildReconnectCheckScript("scope-abc", "/proj/a")
	if !strings.Contains(script, "127.0.0.1:3001") || !strings.Contains(script, "auth_bypass") || !strings.Contains(script, "scope-abc") || !strings.Contains(script, "check_shared_mount") {
		t.Fatal("reconnect check script must reuse listener, auth, active.scope, and shared mount checks")
	}
}

func TestUIOwnerOnlyMountCheck(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	_, body, found := strings.Cut(webWorkbenchEnsureScript, "check_shared_mount() {")
	body, _, end := strings.Cut(body, "cage_ensure_body() {")
	if !found || !end {
		t.Fatal("missing mount check")
	}
	// Simulate an elevated lock holder that cannot stat the owner's mount.
	script := `set -eu
SUDO_UID=1000 SUDO_GID=1000
setpriv() {
  [ "$*" = "--reuid=1000 --regid=1000 --init-groups --no-new-privs realpath -e -- /fake/project/." ] || return 1
  echo /fake/project
}
check_shared_mount() {` + strings.ReplaceAll(body, "$EUID", "0") + "\ncheck_shared_mount /fake/project\n"
	for _, fs := range []string{"fuse.sshfs", "ext4"} {
		table := filepath.Join(t.TempDir(), "mountinfo")
		if err := os.WriteFile(table, []byte("10 1 0:1 / /fake/project rw - "+fs+" x rw\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bash, "-c", script)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "CAGE_MOUNTINFO_PATH=" + table}
		if out, err := cmd.CombinedOutput(); (err == nil) != (fs == "fuse.sshfs") {
			t.Fatalf("%s: %v %s", fs, err, out)
		}
	}
}
