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
	// Sibling file in AGENTS.md parent dir must NOT be exposed in the staged mount.
	siblingSecret := filepath.Join(sharedDir, "sibling-secret.txt")
	if err := os.WriteFile(siblingSecret, []byte("top secret\n"), 0644); err != nil {
		t.Fatal(err)
	}
	portableSkill := filepath.Join(skillsDir, "portable")
	hostSkill := filepath.Join(skillsDir, "mac-only")
	for _, d := range []string{portableSkill, hostSkill} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(portableSkill, "SKILL.md"), []byte("# portable\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSkill, "SKILL.md"), []byte("uses /Users/mac/foo\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Disabled by default when workbench.json has no opt-in and env vars are unset.
	if got := ResolveAgentKitMounts(profile); len(got) != 0 {
		t.Fatalf("expected 0 mounts when disabled, got %+v", got)
	}

	// Setting only AGENTS.md env var must NOT auto-populate the default skills dir.
	t.Setenv(AgentKitAgentsMDEnv, agentsMD)
	t.Setenv(AgentKitSkillsDirEnv, "")
	if got := ResolveAgentKitMounts(profile); len(got) != 1 || got[0].MountPoint != GuestAgentKitMountPoint {
		t.Fatalf("single env var must mount only AGENTS.md, got %+v", got)
	}
	t.Setenv(AgentKitAgentsMDEnv, "")

	// Enabled via workbench.json stages both read-only mount points with strict filtering.
	wb := `{"enable_agent_kit_mount":true,"agent_kit_agents_md":"` + filepath.ToSlash(agentsMD) + `","agent_kit_skills_dir":"` + filepath.ToSlash(skillsDir) + `"}`
	if err := os.WriteFile(filepath.Join(profile, "workbench.json"), []byte(wb), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := PrepareAgentKitStage(profile)
	if err != nil {
		t.Fatalf("PrepareAgentKitStage failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 ro mounts, got %+v", got)
	}
	if got[0].MountPoint != GuestAgentKitMountPoint || got[1].MountPoint != GuestSkillsMountPoint {
		t.Fatalf("unexpected mount points: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(got[0].Location, "AGENTS.md")); err != nil {
		t.Fatalf("staged AGENTS.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(got[0].Location, "sibling-secret.txt")); !os.IsNotExist(err) {
		t.Fatal("sibling file in AGENTS.md parent dir must NOT be staged")
	}
	if _, err := os.Stat(filepath.Join(got[1].Location, "portable", "SKILL.md")); err != nil {
		t.Fatalf("portable skill missing from stage: %v", err)
	}
	if _, err := os.Stat(filepath.Join(got[1].Location, "mac-only")); !os.IsNotExist(err) {
		t.Fatal("host-only skill must NOT be staged")
	}

	// Disabling removes the staged directory.
	if err := os.WriteFile(filepath.Join(profile, "workbench.json"), []byte(`{"enable_agent_kit_mount":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	if off, err := PrepareAgentKitStage(profile); err != nil || len(off) != 0 {
		t.Fatalf("expected stage cleared when disabled, got %+v err=%v", off, err)
	}
	if _, err := os.Stat(agentKitStageDir(profile)); !os.IsNotExist(err) {
		t.Fatal("agent-kit-stage dir must be removed when disabled")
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
