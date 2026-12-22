package cage

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Neutral guest mount points (zero product identity markers).
	GuestAgentKitMountPoint = "/mnt/host-agent-kit/shared"
	GuestSkillsMountPoint   = "/mnt/host-skills"

	AgentKitAgentsMDEnv  = "CAGE_AGENT_KIT_AGENTS_MD"
	AgentKitSkillsDirEnv = "CAGE_AGENT_KIT_SKILLS_DIR"

	agentKitStageDirName = "agent-kit-stage"
	maxSkillScanBytes    = 256 * 1024
)

var (
	hostOnlySkillNames = map[string]bool{"cua-driver": true}
	hostPathPatterns   = []*regexp.Regexp{
		regexp.MustCompile(`(^|[^A-Za-z0-9_])/Users/[^/\s'"\` + "`" + `)]+/`),
		regexp.MustCompile(`/Library/Application Support/`),
		regexp.MustCompile(`~/Library/`),
		regexp.MustCompile(`/Applications/`),
		regexp.MustCompile(`\bosascript\b`),
		regexp.MustCompile(`(?i)\bcua-driver\b`),
		regexp.MustCompile(`\bpbcopy\b`),
		regexp.MustCompile(`(?:/usr/bin/security\b|\bsecurity\s+(?:find|add|delete|dump|unlock|lock|create|list|show|import|export)(?:-(?:generic-password|internet-password|keychain|keychains|certificates|identity|cms|db))?\b)`),
	}
	skillTextExtensions = map[string]bool{
		".md": true, ".txt": true, ".json": true, ".yaml": true, ".yml": true,
		".toml": true, ".sh": true, ".bash": true, ".zsh": true, ".py": true,
		".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".applescript": true,
	}
	secretFileNames = map[string]bool{
		"cc-switch.db": true, "auth.json": true, "credentials.json": true,
		".credentials.json": true, "id_rsa": true, "id_ed25519": true, ".env": true,
	}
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
	// Never mount filesystem root, home root, credential dirs, profile dir
	// (or its parents/subdirectories), or a directory containing secrets or
	// CC Switch's live runtime database.
	if resolved == string(filepath.Separator) || filepath.Dir(resolved) == resolved {
		return "", false
	}
	sep := string(filepath.Separator)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if resolvedHome, err := filepath.EvalSymlinks(home); err == nil {
			if resolved == resolvedHome {
				return "", false
			}
			if resolved == filepath.Join(resolvedHome, ".cc-switch") {
				return "", false
			}
			for _, forbidden := range []string{".ssh", ".gnupg", ".aws", ".codex", ".claude", ".gemini"} {
				fp := filepath.Join(resolvedHome, forbidden)
				if resolved == fp || strings.HasPrefix(resolved, fp+sep) {
					return "", false
				}
			}
		}
	}
	if profile != "" {
		if absProf, err := filepath.Abs(profile); err == nil {
			if resolvedProf, err := filepath.EvalSymlinks(absProf); err == nil {
				if resolved == resolvedProf ||
					strings.HasPrefix(resolvedProf, resolved+sep) ||
					strings.HasPrefix(resolved, resolvedProf+sep) {
					return "", false
				}
			}
		}
	}
	for _, secretFile := range []string{"cc-switch.db", "auth.json", "credentials.json", ".credentials.json", "id_rsa", "id_ed25519"} {
		if _, err := os.Stat(filepath.Join(resolved, secretFile)); err == nil {
			return "", false
		}
	}
	return resolved, true
}

type agentKitSources struct {
	agentsFile string
	skillsDir  string
}

func resolveAgentKitSources(profile string) agentKitSources {
	prefs := readWorkbenchMountPrefs(profile)
	envAgents := strings.TrimSpace(os.Getenv(AgentKitAgentsMDEnv))
	envSkills := strings.TrimSpace(os.Getenv(AgentKitSkillsDirEnv))
	if !prefs.EnableAgentKitMount && envAgents == "" && envSkills == "" {
		return agentKitSources{}
	}
	home, _ := os.UserHomeDir()
	var agentsPath, skillsPath string
	if prefs.EnableAgentKitMount {
		agentsPath = strings.TrimSpace(prefs.AgentKitAgentsMD)
		if agentsPath == "" && home != "" {
			agentsPath = filepath.Join(home, "Project", "agent-kit", "shared", "AGENTS.md")
		}
		skillsPath = strings.TrimSpace(prefs.AgentKitSkillsDir)
		if skillsPath == "" && home != "" {
			skillsPath = filepath.Join(home, ".cc-switch", "skills")
		}
	}
	if envAgents != "" {
		agentsPath = envAgents
	}
	if envSkills != "" {
		skillsPath = envSkills
	}

	var src agentKitSources
	if agentsPath != "" {
		resolvedAgents := agentsPath
		if r, err := filepath.EvalSymlinks(agentsPath); err == nil {
			resolvedAgents = r
		}
		targetFile := resolvedAgents
		agentsDir := resolvedAgents
		if info, err := os.Stat(resolvedAgents); err == nil {
			if info.IsDir() {
				targetFile = filepath.Join(resolvedAgents, "AGENTS.md")
			} else {
				agentsDir = filepath.Dir(resolvedAgents)
			}
		}
		if _, ok := safeReadOnlyHostDir(agentsDir, profile); ok {
			if info, err := os.Stat(targetFile); err == nil && !info.IsDir() {
				src.agentsFile = targetFile
			}
		}
	}
	if dir, ok := safeReadOnlyHostDir(skillsPath, profile); ok {
		src.skillsDir = dir
	}
	return src
}

func isIgnoredSkillDirName(name string) bool {
	switch strings.ToLower(name) {
	case ".git", "node_modules", "__pycache__":
		return true
	default:
		return false
	}
}

func isRejectedSkillTarget(target, resolvedRoot string) bool {
	rel, err := filepath.Rel(resolvedRoot, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if hostOnlySkillNames[strings.ToLower(parts[0])] {
		return true
	}
	for _, p := range parts {
		if isIgnoredSkillDirName(p) {
			return true
		}
	}
	return false
}

func isSafeSkillTextFile(path string, names ...string) bool {
	checkText := false
	for _, n := range names {
		if secretFileNames[strings.ToLower(n)] {
			return false
		}
		ext := strings.ToLower(filepath.Ext(n))
		if ext == "" || skillTextExtensions[ext] {
			checkText = true
		}
	}
	if !checkText {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	buf := make([]byte, maxSkillScanBytes)
	n, _ := io.ReadFull(f, buf)
	_ = f.Close()
	data := buf[:n]
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	for _, pat := range hostPathPatterns {
		if pat.Match(data) {
			return false
		}
	}
	return true
}

func scanSkillDir(dir, resolvedRoot string, visited map[string]bool) bool {
	if visited[dir] || len(visited) > 32 {
		return false
	}
	visited[dir] = true
	defer delete(visited, dir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	sep := string(filepath.Separator)
	for _, d := range entries {
		name := d.Name()
		if secretFileNames[strings.ToLower(name)] {
			return false
		}
		path := filepath.Join(dir, name)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(path)
			if err != nil || !strings.HasPrefix(target, resolvedRoot+sep) || isRejectedSkillTarget(target, resolvedRoot) {
				return false
			}
			info, err := os.Stat(target)
			if err != nil {
				return false
			}
			if info.IsDir() {
				if !scanSkillDir(target, resolvedRoot, visited) {
					return false
				}
				continue
			}
			if !info.Mode().IsRegular() || !isSafeSkillTextFile(target, name, filepath.Base(target)) {
				return false
			}
			continue
		}
		if d.IsDir() {
			if isIgnoredSkillDirName(name) {
				continue
			}
			if !scanSkillDir(path, resolvedRoot, visited) {
				return false
			}
			continue
		}
		if !d.Type().IsRegular() || !isSafeSkillTextFile(path, name) {
			return false
		}
	}
	return true
}

func resolvePortableHostSkill(skillDir, skillsRoot string) (resolvedSkill, resolvedRoot string, ok bool) {
	if hostOnlySkillNames[strings.ToLower(filepath.Base(skillDir))] {
		return "", "", false
	}
	resolvedRoot, err := filepath.EvalSymlinks(skillsRoot)
	if err != nil {
		return "", "", false
	}
	resolvedSkill, err = filepath.EvalSymlinks(skillDir)
	if err != nil {
		return "", "", false
	}
	sep := string(filepath.Separator)
	if !strings.HasPrefix(resolvedSkill, resolvedRoot+sep) || isRejectedSkillTarget(resolvedSkill, resolvedRoot) {
		return "", "", false
	}
	skillMD := filepath.Join(resolvedSkill, "SKILL.md")
	resolvedMD, err := filepath.EvalSymlinks(skillMD)
	if err != nil || !strings.HasPrefix(resolvedMD, resolvedRoot+sep) {
		return "", "", false
	}
	if info, err := os.Stat(resolvedMD); err != nil || !info.Mode().IsRegular() {
		return "", "", false
	}
	if !scanSkillDir(resolvedSkill, resolvedRoot, map[string]bool{}) {
		return "", "", false
	}
	return resolvedSkill, resolvedRoot, true
}

func copyRegularFileRO(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0444)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copySkillDirRO(srcDir, dstDir, resolvedRoot string, visited map[string]bool) error {
	if visited[srcDir] || len(visited) > 32 {
		return fs.ErrInvalid
	}
	visited[srcDir] = true
	defer delete(visited, srcDir)

	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	sep := string(filepath.Separator)
	for _, d := range entries {
		name := d.Name()
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		if d.Type()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(srcPath)
			if err != nil || !strings.HasPrefix(target, resolvedRoot+sep) || isRejectedSkillTarget(target, resolvedRoot) {
				return fs.ErrPermission
			}
			info, err := os.Stat(target)
			if err != nil {
				return err
			}
			if info.IsDir() {
				if err := copySkillDirRO(target, dstPath, resolvedRoot, visited); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				return fs.ErrInvalid
			}
			if err := copyRegularFileRO(target, dstPath); err != nil {
				return err
			}
			continue
		}
		if d.IsDir() {
			if isIgnoredSkillDirName(name) {
				continue
			}
			if err := copySkillDirRO(srcPath, dstPath, resolvedRoot, visited); err != nil {
				return err
			}
			continue
		}
		if !d.Type().IsRegular() {
			return fs.ErrInvalid
		}
		if err := copyRegularFileRO(srcPath, dstPath); err != nil {
			return err
		}
	}
	return nil
}

func agentKitStageDir(profile string) string {
	return filepath.Join(profile, agentKitStageDirName)
}

// PrepareAgentKitStage rebuilds the profile-private read-only staging dirs so
// ONLY the selected AGENTS.md file and portable filtered skills are mounted
// into the guest (never exposing sibling files in AGENTS.md's parent dir or
// host-only skills). Removes the stage dir when disabled.
func PrepareAgentKitStage(profile string) ([]ReadOnlyHostMount, error) {
	if profile == "" {
		return nil, nil
	}
	stageRoot := agentKitStageDir(profile)
	src := resolveAgentKitSources(profile)
	if src.agentsFile == "" && src.skillsDir == "" {
		_ = os.RemoveAll(stageRoot)
		return nil, nil
	}
	tmpRoot := stageRoot + ".tmp"
	_ = os.RemoveAll(tmpRoot)
	var mounts []ReadOnlyHostMount
	if src.agentsFile != "" {
		sharedStage := filepath.Join(tmpRoot, "shared")
		if err := os.MkdirAll(sharedStage, 0755); err != nil {
			_ = os.RemoveAll(tmpRoot)
			return nil, err
		}
		if err := copyRegularFileRO(src.agentsFile, filepath.Join(sharedStage, "AGENTS.md")); err != nil {
			_ = os.RemoveAll(tmpRoot)
			return nil, err
		}
		mounts = append(mounts, ReadOnlyHostMount{
			Location:   filepath.Join(stageRoot, "shared"),
			MountPoint: GuestAgentKitMountPoint,
		})
	}
	if src.skillsDir != "" {
		skillsStage := filepath.Join(tmpRoot, "skills")
		if err := os.MkdirAll(skillsStage, 0755); err != nil {
			_ = os.RemoveAll(tmpRoot)
			return nil, err
		}
		entries, err := os.ReadDir(src.skillsDir)
		if err == nil {
			for _, entry := range entries {
				name := entry.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				srcSkill := filepath.Join(src.skillsDir, name)
				info, statErr := os.Stat(srcSkill)
				if statErr != nil || !info.IsDir() {
					continue
				}
				resolvedSkill, resolvedRoot, ok := resolvePortableHostSkill(srcSkill, src.skillsDir)
				if !ok {
					continue
				}
				if err := copySkillDirRO(resolvedSkill, filepath.Join(skillsStage, name), resolvedRoot, map[string]bool{}); err != nil {
					_ = os.RemoveAll(tmpRoot)
					return nil, err
				}
			}
		}
		mounts = append(mounts, ReadOnlyHostMount{
			Location:   filepath.Join(stageRoot, "skills"),
			MountPoint: GuestSkillsMountPoint,
		})
	}
	// Make staged dirs writable long enough to swap out the old stage cleanly.
	if err := os.RemoveAll(stageRoot); err != nil {
		_ = os.RemoveAll(tmpRoot)
		return nil, err
	}
	if err := os.Rename(tmpRoot, stageRoot); err != nil {
		_ = os.RemoveAll(tmpRoot)
		return nil, err
	}
	return mounts, nil
}

// ResolveAgentKitMounts returns the expected staged read-only host mounts for
// AGENTS.md and filtered portable skills without modifying disk state.
func ResolveAgentKitMounts(profile string) []ReadOnlyHostMount {
	if profile == "" {
		return nil
	}
	src := resolveAgentKitSources(profile)
	stageRoot := agentKitStageDir(profile)
	var mounts []ReadOnlyHostMount
	if src.agentsFile != "" {
		mounts = append(mounts, ReadOnlyHostMount{
			Location:   filepath.Join(stageRoot, "shared"),
			MountPoint: GuestAgentKitMountPoint,
		})
	}
	if src.skillsDir != "" {
		mounts = append(mounts, ReadOnlyHostMount{
			Location:   filepath.Join(stageRoot, "skills"),
			MountPoint: GuestSkillsMountPoint,
		})
	}
	return mounts
}
