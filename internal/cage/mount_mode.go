package cage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type workbenchMountPrefs struct {
	ProjectMountMode string `json:"project_mount_mode"`
}

func readWorkbenchMountPrefs(profile string) workbenchMountPrefs {
	var p workbenchMountPrefs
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
