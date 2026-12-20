package cage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveAgentKitMountsStrictlyReadOnlyAndExcludesDBDir(t *testing.T) {
	profile := t.TempDir()
	root := t.TempDir()

	sharedDir := filepath.Join(root, "agent-kit", "shared")
	skillsDir := filepath.Join(root, "cc-switch", "skills")
	if err := os.MkdirAll(sharedDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillsDir, 0755); err != nil {
		t.Fatal(err)
	}
	agentsMD := filepath.Join(sharedDir, "AGENTS.md")
	if err := os.WriteFile(agentsMD, []byte("# rules\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Disabled by default when workbench.json has no opt-in and env vars are unset.
	if got := ResolveAgentKitMounts(profile); len(got) != 0 {
		t.Fatalf("expected 0 mounts when disabled, got %+v", got)
	}

	// Enabled via workbench.json resolves both read-only mount points.
	wb := `{"enable_agent_kit_mount":true,"agent_kit_agents_md":"` + filepath.ToSlash(agentsMD) + `","agent_kit_skills_dir":"` + filepath.ToSlash(skillsDir) + `"}`
	if err := os.WriteFile(filepath.Join(profile, "workbench.json"), []byte(wb), 0600); err != nil {
		t.Fatal(err)
	}
	got := ResolveAgentKitMounts(profile)
	if len(got) != 2 {
		t.Fatalf("expected 2 ro mounts, got %+v", got)
	}
	if got[0].MountPoint != GuestAgentKitMountPoint || got[1].MountPoint != GuestSkillsMountPoint {
		t.Fatalf("unexpected mount points: %+v", got)
	}

	// Directory containing cc-switch.db must NEVER be mounted.
	ccRoot := filepath.Join(root, "cc-switch")
	if err := os.WriteFile(filepath.Join(ccRoot, "cc-switch.db"), []byte("sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := safeReadOnlyHostDir(ccRoot, profile); ok {
		t.Fatal("directory containing cc-switch.db must be refused")
	}
}
