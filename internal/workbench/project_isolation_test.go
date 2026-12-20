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
	if err := os.WriteFile(filepath.Join(gitDirA, "gitdir"), []byte(filepath.Join(worktreeA, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if gotCommon := normalizeHostPath(resolveGitWorktreeCommonRoot(worktreeA)); gotCommon != normalizeHostPath(projA) {
		t.Fatalf("resolveGitWorktreeCommonRoot(%q) = %q, want %q", worktreeA, gotCommon, projA)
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

	// Parent/child dir bug regression: when parent dir is mounted and only subA is allowed,
	// parent must be placed into AncestorViews so siblings under parent are hidden.
	parentDir := filepath.Join(root, "parent")
	subA := filepath.Join(parentDir, "sub-a")
	subB := filepath.Join(parentDir, "sub-b")
	for _, d := range []string{subA, subB} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	planParent := buildProjectIsolationPlan([]string{subA}, []string{parentDir, projB})
	if len(planParent.AncestorViews) != 1 || planParent.AncestorViews[0].MountGuestPath != guestPath(parentDir) {
		t.Fatalf("expected ancestor view for %s, got %+v", parentDir, planParent)
	}
	if len(planParent.AncestorViews[0].AllowGuestPaths) != 1 || planParent.AncestorViews[0].AllowGuestPaths[0] != guestPath(subA) {
		t.Fatalf("expected only %s allowed under ancestor view, got %+v", subA, planParent.AncestorViews[0])
	}
	if len(planParent.MaskGuestPaths) != 1 || planParent.MaskGuestPaths[0] != guestPath(projB) {
		t.Fatalf("expected %s masked, got %+v", projB, planParent.MaskGuestPaths)
	}

	// Global session (empty allowed list) masks ALL mounted projects.
	globalPlan := buildProjectIsolationPlan(nil, []string{projA, projB})
	if len(globalPlan.MaskGuestPaths) != 2 {
		t.Fatalf("expected global session to mask all 2 projects, got %+v", globalPlan)
	}

	// Single-project session has nothing to mask and returns command unchanged.
	if none := buildProjectIsolationPlan([]string{projA}, []string{projA}); !none.empty() {
		t.Fatalf("single project should mask nothing, got %+v", none)
	}
	if unchanged := wrapProjectIsolationPlan(projectIsolationPlan{}, "exec claude -p ping"); unchanged != "exec claude -p ping" {
		t.Fatalf("empty plan must not wrap with sudo unshare, got %s", unchanged)
	}

	// Wrapped script uses private unshare -m + rprivate + empty RO tmpfs + setpriv --no-new-privs.
	wrapped := wrapProjectMountNamespace(mask, "exec claude -p ping")
	for _, want := range []string{
		"unshare -m",
		"mount --make-rprivate /",
		"mount -t tmpfs -o ro,size=4k,mode=0000 tmpfs",
		guestPath(projB),
		"setpriv --reuid=",
		"--no-new-privs",
		"exec claude -p ping",
	} {
		if !strings.Contains(wrapped, want) {
			t.Fatalf("wrapped isolation script missing %q:\n%s", want, wrapped)
		}
	}
	wrappedParent := wrapProjectIsolationPlan(planParent, "exec claude -p ping")
	for _, want := range []string{
		"tmpfs -o rw,size=64k,mode=0555 tmpfs",
		"mount -o remount,ro",
		guestPath(subA),
		guestPath(parentDir),
	} {
		if !strings.Contains(wrappedParent, want) {
			t.Fatalf("wrapped ancestor isolation script missing %q:\n%s", want, wrappedParent)
		}
	}
}
