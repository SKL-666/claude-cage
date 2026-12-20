package cage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRouteADispatchWrapperCodexAndAgyWorktreeAndSummary(t *testing.T) {
	skipGuestScriptOnWindows(t)
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoDir, 0755); err != nil {
		t.Fatal(err)
	}

	// Initialize a small git repo to exercise --worktree and git diff --stat.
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

	// Write dispatch wrapper and stub codex & agy binaries.
	dispatchPath := filepath.Join(binDir, "agent-dispatch")
	if err := os.WriteFile(dispatchPath, []byte(routeADispatch), 0755); err != nil {
		t.Fatal(err)
	}
	codexStub := `#!/usr/bin/env bash
set -euo pipefail
out=""
cwd=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -C) cwd="$2"; shift 2 ;;
    *) shift ;;
  esac
done
echo "NOISY_INTERNAL_LOG_LINE_THAT_SHOULD_NOT_LEAK"
printf 'v2\n' >> "$cwd/app.txt"
printf 'Codex final summary: updated app.txt\n' > "$out"
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(codexStub), 0755); err != nil {
		t.Fatal(err)
	}
	agyStub := `#!/usr/bin/env bash
set -euo pipefail
has_no_server=0
for arg in "$@"; do
  if [ "$arg" = "--no-server" ]; then has_no_server=1; fi
done
if [ "$has_no_server" != "1" ]; then
  echo "missing --no-server" >&2
  exit 9
fi
echo "NOISY_AGY_PROGRESS"
echo '{"result":"Agy final conclusion: clean plan"}'
`
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(agyStub), 0755); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))

	// 1) Codex dispatch with --worktree task-1 creates repo/.worktrees/task-1 and returns summary + diff stat only.
	cmd := exec.Command(dispatchPath, "codex", "--cwd", repoDir, "--worktree", "task-1", "--sandbox", "workspace-write", "update app")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("codex dispatch failed: %v\n%s", err, out)
	}
	text := string(out)
	if !strings.Contains(text, "Codex final summary: updated app.txt") || !strings.Contains(text, "app.txt | 1 +") {
		t.Fatalf("expected final summary and git diff --stat, got:\n%s", text)
	}
	if strings.Contains(text, "NOISY_INTERNAL_LOG_LINE_THAT_SHOULD_NOT_LEAK") {
		t.Fatalf("worker noise leaked into Claude summary:\n%s", text)
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".worktrees", "task-1", "app.txt")); err != nil {
		t.Fatalf("expected isolated worktree under .worktrees/task-1: %v", err)
	}

	// 2) Agy dispatch defaults to --no-server and extracts JSON result without noise.
	cmd2 := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--mode", "plan", "analyze repo")
	cmd2.Env = env
	out2, err := cmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("agy dispatch failed: %v\n%s", err, out2)
	}
	text2 := string(out2)
	if !strings.Contains(text2, "Agy final conclusion: clean plan") {
		t.Fatalf("expected agy JSON conclusion, got:\n%s", text2)
	}
	if strings.Contains(text2, "NOISY_AGY_PROGRESS") {
		t.Fatalf("agy worker noise leaked:\n%s", text2)
	}

	// 3) Reject path traversal (..) in --worktree.
	badWT := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "..", "--mode", "plan", "noop")
	badWT.Env = env
	if badOut, err := badWT.CombinedOutput(); err == nil {
		t.Fatalf("expected --worktree .. to be rejected, got:\n%s", badOut)
	}

	// 4) Reject invalid --mode enum.
	badMode := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--mode", "yolo", "noop")
	badMode.Env = env
	if badOut, err := badMode.CombinedOutput(); err == nil {
		t.Fatalf("expected invalid --mode to be rejected, got:\n%s", badOut)
	}

	// 5) Refuse dirty existing worktree without --reuse-worktree.
	dirtyCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--worktree", "task-1", "--mode", "plan", "noop")
	dirtyCmd.Env = env
	if dirtyOut, err := dirtyCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected dirty worktree refusal without --reuse-worktree, got:\n%s", dirtyOut)
	}

	// 6) Multi-line pretty-printed JSON from agy parses cleanly.
	agyPretty := "#!/usr/bin/env bash\nprintf '{\\n  \"result\": \"Multi-line JSON ok\"\\n}\\n'\n"
	if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(agyPretty), 0755); err != nil {
		t.Fatal(err)
	}
	prettyCmd := exec.Command(dispatchPath, "agy", "--cwd", repoDir, "--mode", "plan", "pretty")
	prettyCmd.Env = env
	prettyOut, err := prettyCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(prettyOut), "Multi-line JSON ok") {
		t.Fatalf("multi-line agy JSON failed: err=%v out=%s", err, prettyOut)
	}
}

func TestInstallChromeHelperUsesOfficialARM64Deb(t *testing.T) {
	if !strings.Contains(guestInstallChrome, "https://dl.google.com/linux/direct/google-chrome-stable_current_arm64.deb") {
		t.Fatal("install-chrome helper must use official ARM64 deb URL")
	}
	if strings.Contains(guestInstallChrome, "/usr/bin/chromium") {
		t.Fatal("install-chrome helper must not reference retired /usr/bin/chromium")
	}
}
