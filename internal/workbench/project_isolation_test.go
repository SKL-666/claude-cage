package workbench

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectIsolationMasksSiblingProjectsAndAllowsWorktrees(t *testing.T) {
	root := t.TempDir()
	projA := filepath.Join(root, "project-a")
	projB := filepath.Join(root, "project-b")
	worktreeA := filepath.Join(projA, ".worktrees", "task-42")
	gitDirA := filepath.Join(projA, ".git", "worktrees", "task-42")
	for _, d := range []string{projA, projB, worktreeA, gitDirA} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(worktreeA, ".git"), []byte("gitdir: ../../.git/worktrees/task-42\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDirA, "commondir"), []byte("../..\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Session opened in project A must mask project B, while keeping project A visible.
	mask := projectIsolationMaskPaths([]string{projA}, []string{projA, projB})
	if len(mask) != 1 || mask[0] != guestPath(projB) {
		t.Fatalf("project A mask = %v, want [%s]", mask, guestPath(projB))
	}

	// Session opened inside <repo>/.worktrees/<task-id> preserves parent repo A and masks project B.
	maskWT := projectIsolationMaskPaths([]string{worktreeA}, []string{projA, projB})
	if len(maskWT) != 1 || maskWT[0] != guestPath(projB) {
		t.Fatalf("worktree A mask = %v, want [%s]", maskWT, guestPath(projB))
	}

	// Single-project session has nothing to mask.
	if none := projectIsolationMaskPaths([]string{projA}, []string{projA}); len(none) != 0 {
		t.Fatalf("single project should mask nothing, got %v", none)
	}

	// Wrapped script uses private unshare -m + rprivate + empty RO tmpfs + setpriv.
	wrapped := wrapProjectMountNamespace(mask, "exec claude -p ping")
	for _, want := range []string{
		"unshare -m",
		"mount --make-rprivate /",
		"mount -t tmpfs -o ro,size=4k,mode=0000 tmpfs",
		guestPath(projB),
		"setpriv --reuid=",
		"exec claude -p ping",
	} {
		if !strings.Contains(wrapped, want) {
			t.Fatalf("wrapped isolation script missing %q:\n%s", want, wrapped)
		}
	}
}
