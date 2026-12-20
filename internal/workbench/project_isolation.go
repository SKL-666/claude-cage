package workbench

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"al.essio.dev/pkg/shellescape"
)

// resolveGitWorktreeCommonRoot detects when dir is a git worktree (either
// `<repo>/.worktrees/<task-id>` or an external worktree) and returns the host
// repository root that owns `.git`, or "" if dir is not a linked worktree.
func resolveGitWorktreeCommonRoot(dir string) string {
	if dir == "" {
		return ""
	}
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Stat(dotGit)
	if err != nil || info.IsDir() {
		return ""
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	const prefix = "gitdir:"
	if !strings.HasPrefix(strings.ToLower(line), prefix) {
		return ""
	}
	gitDir := strings.TrimSpace(line[len(prefix):])
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Clean(filepath.Join(dir, gitDir))
	}
	commonRaw, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return ""
	}
	rel := strings.TrimSpace(string(commonRaw))
	if rel == "" {
		return ""
	}
	commonDir := rel
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Clean(filepath.Join(gitDir, rel))
	} else {
		commonDir = filepath.Clean(commonDir)
	}
	if commonDir == "" || filepath.Base(commonDir) != ".git" {
		return ""
	}
	// Require reciprocal registration: <gitDir>/gitdir must point back to dir/.git.
	backRaw, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return ""
	}
	back := strings.TrimSpace(string(backRaw))
	if back == "" {
		return ""
	}
	if !filepath.IsAbs(back) {
		back = filepath.Clean(filepath.Join(gitDir, back))
	} else {
		back = filepath.Clean(back)
	}
	resolvedDotGit, err1 := filepath.EvalSymlinks(dotGit)
	resolvedBack, err2 := filepath.EvalSymlinks(back)
	if err1 != nil || err2 != nil || resolvedDotGit != resolvedBack {
		return ""
	}
	return filepath.Dir(commonDir)
}

func pathWithinOrEqual(child, parent string) bool {
	c := filepath.Clean(child)
	p := filepath.Clean(parent)
	if c == p {
		return true
	}
	return strings.HasPrefix(c, p+string(filepath.Separator))
}

// projectIsolationMaskPaths computes the guest mount paths that belong to
// OTHER mounted projects and therefore must be masked inside this session's
// private `unshare -m` mount namespace. It preserves the active workspace, any
// explicitly authorized extra folders (e.g. --add-dir), `<repo>/.worktrees/*`
// under the active repo, and an already-authorized parent repo for a linked
// git worktree.
func projectIsolationMaskPaths(allowedHostPaths, mountedHostPaths []string) []string {
	if len(allowedHostPaths) == 0 || len(mountedHostPaths) == 0 {
		return nil
	}
	mountedSet := make(map[string]bool, len(mountedHostPaths))
	cleanMounted := make([]string, 0, len(mountedHostPaths))
	for _, m := range mountedHostPaths {
		if m == "" {
			continue
		}
		cm := filepath.Clean(m)
		if !mountedSet[cm] {
			mountedSet[cm] = true
			cleanMounted = append(cleanMounted, cm)
		}
	}
	cleanAllowed := make([]string, 0, len(allowedHostPaths)+2)
	for _, a := range allowedHostPaths {
		if a == "" {
			continue
		}
		ca := filepath.Clean(a)
		cleanAllowed = append(cleanAllowed, ca)
		if commonRoot := resolveGitWorktreeCommonRoot(ca); commonRoot != "" {
			cr := filepath.Clean(commonRoot)
			// Only include the parent git repo if it is itself an exact mounted share.
			for _, m := range cleanMounted {
				if m == cr {
					cleanAllowed = append(cleanAllowed, cr)
					break
				}
			}
		}
	}
	if len(cleanAllowed) == 0 {
		return nil
	}
	seenGuest := map[string]bool{}
	var maskGuest []string
	for _, m := range cleanMounted {
		related := false
		for _, a := range cleanAllowed {
			if pathWithinOrEqual(a, m) || pathWithinOrEqual(m, a) {
				related = true
				break
			}
		}
		if related {
			continue
		}
		gp := guestPath(m)
		if gp != "" && gp != "/" && !seenGuest[gp] {
			seenGuest[gp] = true
			maskGuest = append(maskGuest, gp)
		}
	}
	sort.Strings(maskGuest)
	return maskGuest
}

func projectMountMaskSetup(maskGuestPaths []string) string {
	var b strings.Builder
	for _, gp := range maskGuestPaths {
		q := shellescape.Quote(gp)
		b.WriteString("if [ -d ")
		b.WriteString(q)
		b.WriteString(" ]; then umount -l ")
		b.WriteString(q)
		b.WriteString(" 2>/dev/null || true; mount -t tmpfs -o ro,size=4k,mode=0000 tmpfs ")
		b.WriteString(q)
		b.WriteString("; fi\n")
	}
	return b.String()
}

// wrapProjectMountNamespace isolates a guest session in a private mount
// namespace (`unshare -m`, `mount --make-rprivate /`) that detaches and masks
// all non-current mounted projects with empty unreadable read-only tmpfs
// overlays before dropping root back to the invoking guest UID via setpriv.
// Fails closed (`set -eu`): never falls back to running unisolated.
func wrapProjectMountNamespace(maskGuestPaths []string, command string) string {
	enter := "set -eu\nmount --make-rprivate /\n" +
		projectMountMaskSetup(maskGuestPaths) +
		`exec setpriv --reuid="$SUDO_UID" --regid="$SUDO_GID" --init-groups /bin/bash -c '` + accountNamespaceRunPayload + `'`
	return "exec env ROUTE_COMMAND=" + shellescape.Quote(command) +
		" sudo -n --preserve-env=ROUTE_COMMAND,HOME,USER,LOGNAME,TERM,COLORTERM unshare -m /bin/bash -c " + shellescape.Quote(enter)
}

func (s *Server) sessionMaskGuestPaths(allowedHostPaths ...string) []string {
	envDir := filepath.Clean(s.environmentDir())
	s.mu.Lock()
	mounted := make([]string, 0, len(s.projectShares))
	for path := range s.projectShares {
		if filepath.Clean(path) != envDir {
			mounted = append(mounted, path)
		}
	}
	s.mu.Unlock()
	if saved, err := s.projectPaths(); err == nil {
		for _, p := range saved {
			if !isClientMountPath(p) && filepath.Clean(p) != envDir {
				mounted = append(mounted, p)
			}
		}
	}
	return projectIsolationMaskPaths(allowedHostPaths, mounted)
}
