package workbench

import (
	"os"
	"os/exec"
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

	// A terminal started before project B is added must not inherit B later.
	first := buildProjectIsolationPlan([]string{projA}, []string{projA})
	if projectMountMaskSetup(first) != "" || !strings.Contains(wrapProjectIsolationPlan(first, "exec sh"), "mount --make-rprivate /") {
		t.Fatalf("first project must have a private mount tree without masking itself: %+v", first)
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

func TestOwnerOnlyProjectMaskDoesNotRequireRootStat(t *testing.T) {
	setup := projectMountMaskSetup(projectIsolationPlan{MaskGuestPaths: []string{"/projects/B"}})
	for _, want := range []string{"findmnt -rn --nocanonicalize --mountpoint /projects/B", "umount -cl -- /projects/B", "\nmount -t tmpfs -o ro,size=4k,mode=0000 tmpfs /projects/B\n"} {
		if !strings.Contains(setup, want) || strings.Contains(setup, "|| true") {
			t.Fatalf("missing mandatory mask %q in %s", want, setup)
		}
	}
}

func TestProjectIsolationMasksSharesAddedBeforeUnshare(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	setup := projectMountMaskSetup(projectIsolationPlan{KnownShares: []string{"/tmp/a project", "/tmp/user's project"}})
	const table = `1 0 0:1 / /tmp/a\040project rw - fuse.sshfs x rw
2 0 0:2 / /tmp/user's\040project rw - fuse.sshfs x rw
3 0 0:3 / /tmp/late\040project rw - fuse.sshfs x rw
4 0 0:4 / /tmp/other rw - ext4 x rw
`
	script := "set -eu\numount() { echo detach \"$3\"; }\nmount() { echo mask \"$6\"; }\n" +
		strings.Replace(setup, "< /proc/self/mountinfo", "<<'MOUNTS'", 1) + table + "MOUNTS\n"
	out, err := exec.Command(bash, "-c", script).CombinedOutput()
	if err != nil || string(out) != "detach /tmp/late project\nmask /tmp/late project\n" {
		t.Fatalf("late share: %s %v", out, err)
	}
}
