//go:build windows

package host

import (
	"os"
	"path/filepath"
)

// TrustedSSHExecutable returns the bundled or official Windows OpenSSH client
// without searching a user/project-controlled PATH.
func TrustedSSHExecutable(_ uint32) string {
	exe, _ := os.Executable()
	bundled := filepath.Join(filepath.Dir(exe), "runtime", "openssh", "ssh.exe")
	if st, err := os.Stat(bundled); err == nil && st.Mode().IsRegular() {
		return bundled
	}
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH", "ssh.exe")
}

// FilteredSSHEnvironment returns a minimal, sanitized environment for OpenSSH
// child processes on Windows.
func FilteredSSHEnvironment() []string {
	ssh := TrustedSSHExecutable(0)
	return []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"WINDIR=" + os.Getenv("WINDIR"),
		"ProgramData=" + os.Getenv("ProgramData"),
		"TEMP=" + os.TempDir(),
		"TMP=" + os.TempDir(),
		"PATH=" + filepath.Dir(ssh),
		"LANG=C",
		"LC_ALL=C",
		"TERM=xterm-256color",
	}
}
