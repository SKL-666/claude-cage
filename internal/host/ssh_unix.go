//go:build !windows

package host

import "path/filepath"

// SSHSearchDirs lists the root-managed directories where a Unix host installs
// its OpenSSH client, in preference order. The caller's PATH and CWD are never searched.
var SSHSearchDirs = []string{"/usr/bin", "/run/current-system/sw/bin", "/run/current-system/profile/bin"}

// TrustedSSHExecutableIn searches only the supplied root-managed directories
// for an OpenSSH client owned by owner, resolving symlinks.
func TrustedSSHExecutableIn(dirs []string, owner uint32) string {
	for _, dir := range dirs {
		if path, ok := TrustedExecutable(filepath.Join(dir, "ssh"), owner); ok {
			return path
		}
	}
	return ""
}

// TrustedSSHExecutable returns the first root-owned OpenSSH client path with
// symlinks resolved, or "" when none is installed.
func TrustedSSHExecutable(owner uint32) string {
	return TrustedSSHExecutableIn(SSHSearchDirs, owner)
}

// FilteredSSHEnvironment returns a minimal, sanitized environment for OpenSSH
// child processes that does not leak caller PATH, SSH_AUTH_SOCK, or proxy vars.
func FilteredSSHEnvironment() []string {
	return []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C", "LC_ALL=C", "TERM=xterm-256color"}
}
