//go:build !windows

package cage

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRouteADispatchFlockTimeoutAndSignalCleanup(t *testing.T) {
	skipGuestScriptOnWindows(t)
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	repoDir := filepath.Join(tmp, "repo")
	for _, d := range []string{binDir, repoDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, gitArgs := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, gitArgs...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", gitArgs, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, gitArgs := range [][]string{{"add", "app.txt"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, gitArgs...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", gitArgs, err, out)
		}
	}

	dispatchPath := filepath.Join(binDir, "agent-dispatch")
	if err := os.WriteFile(dispatchPath, []byte(routeADispatch), 0755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	wtDir := filepath.Join(repoDir, ".worktrees", "lock-wt")

	waitForFile := func(path string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", path)
	}

	// 1) Active flock mutual exclusion + immediate kernel release on SIGKILL (even if worker grandchild briefly survives).
	startedFile := filepath.Join(tmp, "hold.started")
	bgPIDFile := filepath.Join(tmp, "hold-bg.pid")
	holdAgy := fmt.Sprintf(`#!/usr/bin/env bash
sleep 30 &
echo "$!" > %q
echo started > %q
sleep 30
`, bgPIDFile, startedFile)
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(holdAgy), 0755); err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--mode", "plan", "hold")
	holder.Env = env
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(startedFile)

	blocked := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--mode", "plan", "blocked")
	blocked.Env = env
	if out, err := blocked.CombinedOutput(); err == nil || !strings.Contains(string(out), "locked") {
		_ = holder.Process.Kill()
		_ = holder.Wait()
		t.Fatalf("expected active flock refusal, got err=%v out=%s", err, out)
	}

	// SIGKILL the supervisor; worker/grandchild must NOT inherit flock fd, so a new dispatch succeeds immediately.
	if err := holder.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL supervisor failed: %v", err)
	}
	_ = holder.Wait()
	bgBytes, err := os.ReadFile(bgPIDFile)
	if err == nil {
		if bgPID, convErr := strconv.Atoi(strings.TrimSpace(string(bgBytes))); convErr == nil && bgPID > 1 {
			defer func() { _ = syscall.Kill(bgPID, syscall.SIGKILL) }()
		}
	}

	agyOK := "#!/usr/bin/env bash\necho '{\"result\":\"flock recovered ok\"}'\n"
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(agyOK), 0755); err != nil {
		t.Fatal(err)
	}
	recoverCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--mode", "plan", "recover")
	recoverCmd.Env = env
	if out, err := recoverCmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "flock recovered ok") {
		t.Fatalf("flock recovery after SIGKILL failed: err=%v out=%s", err, out)
	}
	if bgBytes != nil {
		if bgPID, convErr := strconv.Atoi(strings.TrimSpace(string(bgBytes))); convErr == nil && bgPID > 1 {
			_ = syscall.Kill(bgPID, syscall.SIGKILL)
		}
	}

	// 2) Lock lives under <gitdir>/cage-dispatch.flock and never pollutes git status / git add -A.
	gitAddAgy := "#!/usr/bin/env bash\ntouch example.txt\ngit add -A\necho '{\"result\":\"staged ok\"}'\n"
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(gitAddAgy), 0755); err != nil {
		t.Fatal(err)
	}
	addCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--mode", "plan", "stage")
	addCmd.Env = env
	if out, err := addCmd.CombinedOutput(); err != nil || strings.Contains(string(out), "cage-dispatch") {
		t.Fatalf("dispatch flock leaked into git staging: err=%v out=%s", err, out)
	}
	_ = os.Remove(filepath.Join(wtDir, "example.txt"))
	_ = exec.Command("git", "-C", wtDir, "reset", "-q", "HEAD").Run()

	// 3) --timeout returns 124 and SIGKILLs TERM-ignoring grandchildren in the worker session/process group.
	gcPIDFile := filepath.Join(tmp, "grandchild.pid")
	gcAgy := fmt.Sprintf(`#!/usr/bin/env bash
(trap '' TERM; sleep 30) &
echo "$!" > %q
trap 'exit 0' TERM
sleep 30
`, gcPIDFile)
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(gcAgy), 0755); err != nil {
		t.Fatal(err)
	}
	gcCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--timeout", "1", "--mode", "plan", "grandchild")
	gcCmd.Env = env
	gcErr := gcCmd.Run()
	if exitErr, ok := gcErr.(*exec.ExitError); !ok || exitErr.ExitCode() != 124 {
		t.Fatalf("expected exit 124 on timeout, got %v", gcErr)
	}
	pidBytes, err := os.ReadFile(gcPIDFile)
	if err != nil {
		t.Fatalf("grandchild pid file missing: %v", err)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || gcPID <= 1 {
		t.Fatalf("invalid grandchild pid: %q (%v)", string(pidBytes), err)
	}
	if err := syscall.Kill(gcPID, 0); err == nil {
		_ = syscall.Kill(gcPID, syscall.SIGKILL)
		t.Fatalf("TERM-ignoring grandchild pid=%d survived timeout cleanup", gcPID)
	}

	// 3b) Worker exiting early (or crashing) reaps stray background children in its process group before releasing flock.
	orphanPIDFile := filepath.Join(tmp, "early-exit-orphan.pid")
	orphanAgy := fmt.Sprintf(`#!/usr/bin/env bash
(trap '' TERM; sleep 30) &
echo "$!" > %q
echo '{"result":"done"}'
exit 0
`, orphanPIDFile)
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(orphanAgy), 0755); err != nil {
		t.Fatal(err)
	}
	orphanCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--mode", "plan", "orphan")
	orphanCmd.Env = env
	if out, err := orphanCmd.CombinedOutput(); err != nil {
		t.Fatalf("early-exit worker dispatch failed: %v\n%s", err, out)
	}
	oBytes, err := os.ReadFile(orphanPIDFile)
	if err != nil {
		t.Fatalf("orphan pid file missing: %v", err)
	}
	if oPID, err := strconv.Atoi(strings.TrimSpace(string(oBytes))); err == nil && oPID > 1 {
		if syscall.Kill(oPID, 0) == nil {
			_ = syscall.Kill(oPID, syscall.SIGKILL)
			t.Fatalf("background child pid=%d survived after worker exited", oPID)
		}
	}

	// 4) SIGTERM / SIGHUP forwarding kills worker process group cleanly and releases flock.
	sigStarted := filepath.Join(tmp, "sig.started")
	sigChildFile := filepath.Join(tmp, "sig-child.pid")
	sigAgy := fmt.Sprintf(`#!/usr/bin/env bash
sleep 30 &
echo "$!" > %q
echo started > %q
wait
`, sigChildFile, sigStarted)
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(sigAgy), 0755); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		_ = os.Remove(sigStarted)
		_ = os.Remove(sigChildFile)
		sigCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "lock-wt", "--mode", "plan", "hang")
		sigCmd.Env = env
		sigCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := sigCmd.Start(); err != nil {
			t.Fatal(err)
		}
		waitForFile(sigStarted)
		if sig == syscall.SIGHUP {
			_ = syscall.Kill(-sigCmd.Process.Pid, sig)
		} else {
			_ = sigCmd.Process.Signal(sig)
		}
		if err := sigCmd.Wait(); err == nil {
			t.Fatalf("expected non-zero exit on signal %v", sig)
		}
		cb, err := os.ReadFile(sigChildFile)
		if err != nil {
			t.Fatalf("child pid missing on signal %v: %v", sig, err)
		}
		cPID, _ := strconv.Atoi(strings.TrimSpace(string(cb)))
		if cPID > 1 && syscall.Kill(cPID, 0) == nil {
			_ = syscall.Kill(cPID, syscall.SIGKILL)
			t.Fatalf("worker child pid=%d survived signal %v", cPID, sig)
		}
	}

	// 5) Relative --cwd canonicalization & python3 -I isolation against repo-local signal.py / bad PYTHONHOME.
	parentDir := filepath.Join(tmp, "relparent")
	projDir := filepath.Join(parentDir, "project")
	if err := os.MkdirAll(projDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "signal.py"), []byte("raise RuntimeError('poisoned import')\n"), 0644); err != nil {
		t.Fatal(err)
	}
	codexStub := `#!/usr/bin/env bash
set -euo pipefail
out=""
cflag=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -C) cflag="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf 'pwd=%s cflag=%s\n' "$PWD" "$cflag" > "$out"
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(codexStub), 0755); err != nil {
		t.Fatal(err)
	}
	relCmd := exec.Command(dispatchPath, "codex", "--cwd", "project", "check")
	relCmd.Dir = parentDir
	relCmd.Env = append(env, "PYTHONHOME=/nonexistent-cage-pythonhome")
	relOut, relErr := relCmd.CombinedOutput()
	if relErr != nil {
		t.Fatalf("codex relative --cwd / python3 -I failed: %v\n%s", relErr, relOut)
	}
	realProj, _ := filepath.EvalSymlinks(projDir)
	expectedLine := fmt.Sprintf("pwd=%s cflag=%s", realProj, realProj)
	if !strings.Contains(string(relOut), expectedLine) {
		t.Fatalf("expected %q, got:\n%s", expectedLine, string(relOut))
	}
}

func TestAgentKitRejectsFIFOWithoutBlocking(t *testing.T) {
	skillsDir := t.TempDir()
	fifoSkill := filepath.Join(skillsDir, "fifo-skill")
	if err := os.MkdirAll(fifoSkill, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fifoSkill, "SKILL.md"), []byte("# fifo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoSkill, "pipe"), 0600); err != nil {
		t.Fatalf("mkfifo failed: %v", err)
	}
	if _, _, ok := resolvePortableHostSkill(fifoSkill, skillsDir); ok {
		t.Fatal("skill containing FIFO must be rejected without blocking")
	}
}
