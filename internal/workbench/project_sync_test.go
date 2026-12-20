package workbench

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
)

func TestProjectWatchIgnoresHighFrequencyNoise(t *testing.T) {
	root := "/tmp/repo"
	for _, ignored := range []string{
		"/tmp/repo/node_modules/pkg/index.js",
		"/tmp/repo/.venv/lib/site.py",
		"/tmp/repo/target/debug/app",
		"/tmp/repo/.git/objects/ab/cdef",
		"/tmp/repo/.git/logs/HEAD",
		"/tmp/repo/.DS_Store",
		"/tmp/repo/.cage-mount-probe-1234",
	} {
		if !projectWatchShouldIgnore(root, ignored) {
			t.Errorf("expected %q to be ignored", ignored)
		}
	}
	for _, kept := range []string{
		"/tmp/repo/src/main.go",
		"/tmp/repo/package.json",
		"/tmp/repo/.git/HEAD",
		"/tmp/repo/.worktrees/task-1/main.go",
	} {
		if projectWatchShouldIgnore(root, kept) {
			t.Errorf("expected %q NOT to be ignored", kept)
		}
	}
}

func TestProjectFileWatcherDebouncesHostEdits(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	done := make(chan struct{}, 4)
	w, err := startProjectFileWatcher(dir, 50*time.Millisecond, func(context.Context, []string) {
		calls.Add(1)
		select {
		case done <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatalf("startProjectFileWatcher: %v", err)
	}
	defer w.close()

	// Burst of edits to source files should coalesce cleanly.
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for debounced project cache invalidation")
	}
	if calls.Load() < 1 {
		t.Fatal("expected at least 1 invalidation call")
	}
}

func TestUnifiedDependencyTreeNoPrivateShadowing(t *testing.T) {
	mount := containerenv.NewShareMount(t.TempDir(), "/workspace/demo")
	cmd := mount.Command("/Users/demo/project", projectShareOptions(nil, true))
	for _, forbidden := range []string{"node_modules", ".venv", "/target"} {
		if strings.Contains(cmd, forbidden) {
			t.Fatalf("project mount command must not shadow %q into guest private ext4: %s", forbidden, cmd)
		}
	}
}

func TestInspectVMLayoutAcceptsVirtioFSOnVZWithReadOnlyAgentKit(t *testing.T) {
	s := testServer(t)
	if err := os.MkdirAll(s.environmentDir(), 0700); err != nil {
		t.Fatal(err)
	}
	workspace, err := desktopclient.ValidateWorkspace(s.environmentDir(), s.profile)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sharedDir := filepath.Join(root, "agent-kit", "shared")
	skillsDir := filepath.Join(root, "skills")
	if err := os.MkdirAll(sharedDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillsDir, 0755); err != nil {
		t.Fatal(err)
	}
	agentsMD := filepath.Join(sharedDir, "AGENTS.md")
	if err := os.WriteFile(agentsMD, []byte("# shared\n"), 0644); err != nil {
		t.Fatal(err)
	}
	wb := `{"enable_agent_kit_mount":true,"agent_kit_agents_md":"` + filepath.ToSlash(agentsMD) + `","agent_kit_skills_dir":"` + filepath.ToSlash(skillsDir) + `"}`
	if err := os.WriteFile(filepath.Join(s.profile, "workbench.json"), []byte(wb), 0600); err != nil {
		t.Fatal(err)
	}
	roMounts := cage.ResolveAgentKitMounts(s.profile)
	if len(roMounts) != 2 {
		t.Fatalf("expected 2 staged agent-kit mounts, got %+v", roMounts)
	}
	instDir := filepath.Join(s.profile, "state", "lima", cage.InstanceName(s.profile, workspace))
	if err := os.MkdirAll(instDir, 0700); err != nil {
		t.Fatal(err)
	}
	limaYAML := "vmType: vz\nmountType: virtiofs\nmounts:\n" +
		"  - location: " + workspace + "\n    mountPoint: " + guestPath(workspace) + "\n    writable: true\n" +
		"  - location: " + roMounts[0].Location + "\n    mountPoint: " + roMounts[0].MountPoint + "\n    writable: false\n" +
		"  - location: " + roMounts[1].Location + "\n    mountPoint: " + roMounts[1].MountPoint + "\n    writable: false\n"
	if err := os.WriteFile(filepath.Join(instDir, "lima.yaml"), []byte(limaYAML), 0600); err != nil {
		t.Fatal(err)
	}
	shares, netOK := s.inspectVMLayout()
	if !shares || !netOK {
		t.Fatalf("inspectVMLayout() = (%t, %t), want (true, true)", shares, netOK)
	}
	// Writable agent-kit mount MUST be rejected!
	badYAML := strings.Replace(limaYAML, "mountPoint: "+cage.GuestAgentKitMountPoint+"\n    writable: false", "mountPoint: "+cage.GuestAgentKitMountPoint+"\n    writable: true", 1)
	if err := os.WriteFile(filepath.Join(instDir, "lima.yaml"), []byte(badYAML), 0600); err != nil {
		t.Fatal(err)
	}
	if shares, _ := s.inspectVMLayout(); shares {
		t.Fatal("writable agent-kit mount must be rejected by inspectVMLayout")
	}
}
