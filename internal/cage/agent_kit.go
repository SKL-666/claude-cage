package cage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const (
	// Neutral guest mount points (zero product identity markers).
	GuestAgentKitMountPoint = "/mnt/host-agent-kit/shared"
	GuestSkillsMountPoint   = "/mnt/host-skills"

	AgentKitAgentsMDEnv  = "CAGE_AGENT_KIT_AGENTS_MD"
	AgentKitSkillsDirEnv = "CAGE_AGENT_KIT_SKILLS_DIR"
)

// ReadOnlyHostMount describes a strictly read-only host directory exposed to
// the guest VM for Route A shared instructions and portable skills.
type ReadOnlyHostMount struct {
	Location   string
	MountPoint string
}

type agentKitPrefs struct {
	EnableAgentKitMount bool   `json:"enable_agent_kit_mount"`
	AgentKitAgentsMD    string `json:"agent_kit_agents_md"`
	AgentKitSkillsDir   string `json:"agent_kit_skills_dir"`
	ProjectMountMode    string `json:"project_mount_mode"`
}

func readWorkbenchMountPrefs(profile string) agentKitPrefs {
	var p agentKitPrefs
	if profile == "" {
		return p
	}
	data, err := os.ReadFile(filepath.Join(profile, "workbench.json"))
	if err != nil {
		return p
	}
	_ = json.Unmarshal(data, &p)
	return p
}

// ProjectMountMode returns the normalized project mount preference for profile
// ("auto", "virtiofs", or "reverse-sshfs").
func ProjectMountMode(profile string) string {
	switch strings.TrimSpace(readWorkbenchMountPrefs(profile).ProjectMountMode) {
	case "virtiofs":
		return "virtiofs"
	case "reverse-sshfs":
		return "reverse-sshfs"
	default:
		return "auto"
	}
}

func safeReadOnlyHostDir(dir, profile string) (string, bool) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", false
	}
	// Never mount filesystem root, home root, profile dir, or a directory
	// containing CC Switch's live runtime database.
	if resolved == string(filepath.Separator) || filepath.Dir(resolved) == resolved {
		return "", false
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if resolvedHome, err := filepath.EvalSymlinks(home); err == nil && resolved == resolvedHome {
			return "", false
		}
		if resolved == filepath.Join(home, ".cc-switch") {
			return "", false
		}
	}
	if profile != "" {
		if absProf, err := filepath.Abs(profile); err == nil {
			if resolvedProf, err := filepath.EvalSymlinks(absProf); err == nil {
				if resolved == resolvedProf || strings.HasPrefix(resolvedProf, resolved+string(filepath.Separator)) {
					return "", false
				}
			}
		}
	}
	if _, err := os.Stat(filepath.Join(resolved, "cc-switch.db")); err == nil {
		return "", false
	}
	return resolved, true
}

// ResolveAgentKitMounts returns the validated read-only host mounts for
// agent-kit/shared (containing AGENTS.md) and ~/.cc-switch/skills when enabled
// in workbench.json or via explicit environment variables.
func ResolveAgentKitMounts(profile string) []ReadOnlyHostMount {
	prefs := readWorkbenchMountPrefs(profile)
	envAgents := strings.TrimSpace(os.Getenv(AgentKitAgentsMDEnv))
	envSkills := strings.TrimSpace(os.Getenv(AgentKitSkillsDirEnv))
	if !prefs.EnableAgentKitMount && envAgents == "" && envSkills == "" {
		return nil
	}
	home, _ := os.UserHomeDir()
	agentsPath := prefs.AgentKitAgentsMD
	if envAgents != "" {
		agentsPath = envAgents
	}
	if agentsPath == "" && home != "" {
		agentsPath = filepath.Join(home, "Project", "agent-kit", "shared", "AGENTS.md")
	}
	skillsPath := prefs.AgentKitSkillsDir
	if envSkills != "" {
		skillsPath = envSkills
	}
	if skillsPath == "" && home != "" {
		skillsPath = filepath.Join(home, ".cc-switch", "skills")
	}

	var mounts []ReadOnlyHostMount
	if agentsPath != "" {
		agentsDir := agentsPath
		if info, err := os.Stat(agentsPath); err == nil && !info.IsDir() {
			agentsDir = filepath.Dir(agentsPath)
		}
		if dir, ok := safeReadOnlyHostDir(agentsDir, profile); ok {
			if info, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err == nil && !info.IsDir() {
				mounts = append(mounts, ReadOnlyHostMount{
					Location:   dir,
					MountPoint: GuestAgentKitMountPoint,
				})
			}
		}
	}
	if dir, ok := safeReadOnlyHostDir(skillsPath, profile); ok {
		mounts = append(mounts, ReadOnlyHostMount{
			Location:   dir,
			MountPoint: GuestSkillsMountPoint,
		})
	}
	return mounts
}
