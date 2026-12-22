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
	if err := os.WriteFile(filepath.Join(hostSkill, "SKILL.md"), []byte("uses /Users/alice/foo\n"), 0644); err != nil {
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

func TestAgentKitSecurityRegexAndSymlinkSkills(t *testing.T) {
	profile := t.TempDir()
	root := t.TempDir()
	skillsDir := filepath.Join(root, "skills")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{skillsDir, outsideDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("nope\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1) Portable skill containing ordinary English word "security" MUST be staged.
	secDoc := filepath.Join(skillsDir, "web-sec")
	if err := os.MkdirAll(secDoc, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secDoc, "SKILL.md"), []byte("Follow web security best practices and content-security-policy.\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// 2) Host-only skills invoking macOS Keychain security CLI MUST be rejected.
	for name, body := range map[string]string{
		"kc-find":   "Run security find-generic-password -s foo\n",
		"kc-bin":    "Use /usr/bin/security to read keys\n",
		"kc-cert":   "Run security find-certificate -c dev\n",
		"kc-unlock": "Run security unlock-keychain login.keychain-db\n",
		"kc-import": "Run security import cert.p12 -k tmp.keychain\n",
		"kc-export": "security export -t certs -o archive.pem\n",
	} {
		dir := filepath.Join(skillsDir, name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// 3) Top-level symlinked skill directory + internal compliant symlink inside skillsDir.
	sharedDir := filepath.Join(skillsDir, "_shared_ref")
	if err := os.MkdirAll(sharedDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "guide.md"), []byte("shared safe guide\n"), 0644); err != nil {
		t.Fatal(err)
	}
	realTarget := filepath.Join(skillsDir, "real-linked")
	if err := os.MkdirAll(realTarget, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTarget, "SKILL.md"), []byte("# Linked Skill\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(sharedDir, "guide.md"), filepath.Join(realTarget, "guide.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realTarget, filepath.Join(skillsDir, "alias-skill")); err != nil {
		t.Fatal(err)
	}

	// 4) Symlinked skill escaping skillsDir, smuggling cua-driver, pointing to host-only file, or cycling MUST be rejected.
	outsideSkill := filepath.Join(outsideDir, "escaped")
	if err := os.MkdirAll(outsideSkill, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideSkill, "SKILL.md"), []byte("# Escape\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSkill, filepath.Join(skillsDir, "escaped-alias")); err != nil {
		t.Fatal(err)
	}

	cuaDir := filepath.Join(skillsDir, "cua-driver")
	if err := os.MkdirAll(cuaDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cuaDir, "SKILL.md"), []byte("# Plain helper\n"), 0644); err != nil {
		t.Fatal(err)
	}
	smuggledCua := filepath.Join(skillsDir, "smuggled-cua")
	if err := os.MkdirAll(smuggledCua, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(smuggledCua, "SKILL.md"), []byte("# Wrapper\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cuaDir, filepath.Join(smuggledCua, "helper")); err != nil {
		t.Fatal(err)
	}

	hostRef := filepath.Join(skillsDir, "_host_ref.md")
	if err := os.WriteFile(hostRef, []byte("uses /Users/alice/app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	badInternal := filepath.Join(skillsDir, "bad-internal")
	if err := os.MkdirAll(badInternal, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badInternal, "SKILL.md"), []byte("# ok\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostRef, filepath.Join(badInternal, "leak.md")); err != nil {
		t.Fatal(err)
	}

	cycleSkill := filepath.Join(skillsDir, "cycle-skill")
	if err := os.MkdirAll(cycleSkill, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cycleSkill, "SKILL.md"), []byte("# cycle\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cycleSkill, filepath.Join(cycleSkill, "self")); err != nil {
		t.Fatal(err)
	}

	t.Setenv(AgentKitSkillsDirEnv, skillsDir)
	t.Setenv(AgentKitAgentsMDEnv, "")
	mounts, err := PrepareAgentKitStage(profile)
	if err != nil {
		t.Fatalf("PrepareAgentKitStage failed: %v", err)
	}
	if len(mounts) != 1 || mounts[0].MountPoint != GuestSkillsMountPoint {
		t.Fatalf("expected 1 skills mount, got %+v", mounts)
	}
	staged := mounts[0].Location
	if _, err := os.Stat(filepath.Join(staged, "web-sec", "SKILL.md")); err != nil {
		t.Fatalf("portable skill mentioning 'security' was wrongly dropped: %v", err)
	}
	for _, rejected := range []string{"kc-find", "kc-bin", "kc-cert", "kc-unlock", "kc-import", "kc-export", "cua-driver", "smuggled-cua", "escaped-alias", "bad-internal", "cycle-skill"} {
		if _, err := os.Stat(filepath.Join(staged, rejected)); !os.IsNotExist(err) {
			t.Fatalf("skill %q must NOT be staged", rejected)
		}
	}
	aliasGuide := filepath.Join(staged, "alias-skill", "guide.md")
	linfo, err := os.Lstat(aliasGuide)
	if err != nil {
		t.Fatalf("expected dereferenced internal symlink guide.md in alias-skill: %v", err)
	}
	if !linfo.Mode().IsRegular() || linfo.Mode().Perm() != 0444 {
		t.Fatalf("expected 0444 regular file for dereferenced symlink, got mode=%v", linfo.Mode())
	}
	if b, err := os.ReadFile(aliasGuide); err != nil || string(b) != "shared safe guide\n" {
		t.Fatalf("unexpected guide.md content: %q err=%v", string(b), err)
	}
}
