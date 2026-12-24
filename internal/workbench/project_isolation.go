package workbench

import (
	"fmt"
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

func normalizeHostPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return clean
}

func pathWithinOrEqual(child, parent string) bool {
	c := filepath.Clean(child)
	p := filepath.Clean(parent)
	if c == p {
		return true
	}
	return strings.HasPrefix(c, p+string(filepath.Separator))
}

type ancestorMaskView struct {
	MountGuestPath  string
	AllowGuestPaths []string
}

type projectIsolationPlan struct {
	KnownShares []string
	// Even the first project needs a private mount tree so later shares
	// cannot propagate into an already-running terminal.
	PrivateMounts  bool
	MaskGuestPaths []string
	AncestorViews  []ancestorMaskView
}

func (p projectIsolationPlan) empty() bool {
	return !p.PrivateMounts && len(p.MaskGuestPaths) == 0 && len(p.AncestorViews) == 0
}

// buildProjectIsolationPlan separates mounted project directories into:
//   - MaskGuestPaths: mounted dirs completely unrelated to any allowed path
//     (replaced with an empty unreadable read-only tmpfs).
//   - AncestorViews: mounted dirs that are a strict ancestor of one or more
//     allowed subpaths (replaced with a minimal read-only tmpfs re-exposing
//     ONLY the allowed subpaths, hiding all sibling directories).
//
// When allowedHostPaths is empty (e.g. global CLI mode), ALL mounted project
// directories are masked.
func buildProjectIsolationPlan(allowedHostPaths, mountedHostPaths []string) projectIsolationPlan {
	if len(mountedHostPaths) == 0 {
		return projectIsolationPlan{}
	}
	type mountedEntry struct {
		raw      string
		resolved string
	}
	mountedSet := make(map[string]bool, len(mountedHostPaths))
	cleanMounted := make([]mountedEntry, 0, len(mountedHostPaths))
	for _, m := range mountedHostPaths {
		if m == "" {
			continue
		}
		raw := filepath.Clean(m)
		resolved := normalizeHostPath(raw)
		if !mountedSet[raw] {
			mountedSet[raw] = true
			cleanMounted = append(cleanMounted, mountedEntry{raw: raw, resolved: resolved})
		}
	}
	sort.Slice(cleanMounted, func(i, j int) bool {
		return cleanMounted[i].resolved < cleanMounted[j].resolved
	})

	cleanAllowed := make([]string, 0, len(allowedHostPaths)+2)
	allowedSet := make(map[string]bool, len(allowedHostPaths)+2)
	addAllowed := func(p string) {
		if p == "" {
			return
		}
		cp := normalizeHostPath(p)
		if !allowedSet[cp] {
			allowedSet[cp] = true
			cleanAllowed = append(cleanAllowed, cp)
		}
	}
	for _, a := range allowedHostPaths {
		if a == "" {
			continue
		}
		ca := normalizeHostPath(a)
		addAllowed(ca)
		if commonRoot := resolveGitWorktreeCommonRoot(ca); commonRoot != "" {
			cr := normalizeHostPath(commonRoot)
			// Only include the parent git repo if it is itself an exact mounted share.
			for _, m := range cleanMounted {
				if m.resolved == cr {
					addAllowed(cr)
					break
				}
			}
		}
	}

	plan := projectIsolationPlan{PrivateMounts: len(cleanMounted) > 0}
	ancestorMounts := make([]string, 0)
	for _, m := range cleanMounted {
		exactOrUnderAllowed := false
		var strictChildren []string
		for _, a := range cleanAllowed {
			if pathWithinOrEqual(m.resolved, a) {
				exactOrUnderAllowed = true
				break
			}
			if pathWithinOrEqual(a, m.resolved) && a != m.resolved {
				strictChildren = append(strictChildren, a)
			}
		}
		if exactOrUnderAllowed {
			continue
		}
		gp := guestPath(m.raw)
		if gp == "" || gp == "/" {
			continue
		}
		if len(strictChildren) > 0 {
			seenChild := map[string]bool{}
			var allowGuest []string
			for _, ch := range strictChildren {
				cgp := guestPath(ch)
				// Also include relative path anchored at raw mount when macOS /var -> /private/var differs.
				if rel, relErr := filepath.Rel(m.resolved, ch); relErr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
					cgp = guestPath(filepath.Join(m.raw, rel))
				}
				if cgp != "" && cgp != gp && !seenChild[cgp] {
					seenChild[cgp] = true
					allowGuest = append(allowGuest, cgp)
				}
			}
			sort.Strings(allowGuest)
			plan.AncestorViews = append(plan.AncestorViews, ancestorMaskView{
				MountGuestPath:  gp,
				AllowGuestPaths: allowGuest,
			})
			ancestorMounts = append(ancestorMounts, m.resolved)
			continue
		}
		coveredByAncestor := false
		for _, am := range ancestorMounts {
			if pathWithinOrEqual(m.resolved, am) {
				coveredByAncestor = true
				break
			}
		}
		if coveredByAncestor {
			continue
		}
		plan.MaskGuestPaths = append(plan.MaskGuestPaths, gp)
	}
	sort.Slice(plan.AncestorViews, func(i, j int) bool {
		if len(plan.AncestorViews[i].MountGuestPath) != len(plan.AncestorViews[j].MountGuestPath) {
			return len(plan.AncestorViews[i].MountGuestPath) < len(plan.AncestorViews[j].MountGuestPath)
		}
		return plan.AncestorViews[i].MountGuestPath < plan.AncestorViews[j].MountGuestPath
	})
	sort.Strings(plan.MaskGuestPaths)
	return plan
}

// projectIsolationMaskPaths returns the guest mount paths masked completely
// for compatibility with existing callers and tests.
func projectIsolationMaskPaths(allowedHostPaths, mountedHostPaths []string) []string {
	return buildProjectIsolationPlan(allowedHostPaths, mountedHostPaths).MaskGuestPaths
}

func projectMountMaskSetup(plan projectIsolationPlan) string {
	var b strings.Builder
	// A project can be mounted after the host prepares the plan but before
	// unshare runs. Check the private mount table before starting user code.
	if len(plan.KnownShares) > 0 {
		b.WriteString(`while read -r mid parent dev root target rest; do
  case "$rest" in *" - fuse.sshfs "*) ;; *) continue ;; esac
  printf -v target '%b' "$target"
  case "$target" in
`)
		for _, share := range plan.KnownShares {
			fmt.Fprintf(&b, "    %s) continue ;;\n", shellescape.Quote(share))
		}
		b.WriteString(`  esac
  umount -cl -- "$target"
  mount -t tmpfs -o ro,size=4k,mode=0000 tmpfs "$target"
done < /proc/self/mountinfo
`)
	}
	for viewIdx, view := range plan.AncestorViews {
		mq := shellescape.Quote(view.MountGuestPath)
		stage := fmt.Sprintf("/tmp/.cage-iso-$$-%d", viewIdx)
		sq := shellescape.Quote(stage)
		b.WriteString("[ -d ")
		b.WriteString(mq)
		b.WriteString(" ] || exit 1\n")
		b.WriteString("  rm -rf ")
		b.WriteString(sq)
		b.WriteString("\n  mkdir -p -m 0700 ")
		b.WriteString(sq)
		b.WriteString("\n")
		for idx, agp := range view.AllowGuestPaths {
			aq := shellescape.Quote(agp)
			slot := shellescape.Quote(fmt.Sprintf("%s/%d", stage, idx))
			b.WriteString("  if [ -d ")
			b.WriteString(aq)
			b.WriteString(" ]; then mkdir -p ")
			b.WriteString(slot)
			b.WriteString(" && mount --bind ")
			b.WriteString(aq)
			b.WriteString(" ")
			b.WriteString(slot)
			b.WriteString("; fi\n")
		}
		b.WriteString("  umount -l ")
		b.WriteString(mq)
		b.WriteString(" 2>/dev/null || true\n")
		b.WriteString("  mount -t tmpfs -o rw,size=64k,mode=0555 tmpfs ")
		b.WriteString(mq)
		b.WriteString("\n")
		for idx, agp := range view.AllowGuestPaths {
			aq := shellescape.Quote(agp)
			slot := shellescape.Quote(fmt.Sprintf("%s/%d", stage, idx))
			b.WriteString("  if [ -d ")
			b.WriteString(slot)
			b.WriteString(" ]; then mkdir -p ")
			b.WriteString(aq)
			b.WriteString(" && mount --bind ")
			b.WriteString(slot)
			b.WriteString(" ")
			b.WriteString(aq)
			b.WriteString(" && umount -l ")
			b.WriteString(slot)
			b.WriteString(" 2>/dev/null || true; fi\n")
		}
		b.WriteString("  mount -o remount,ro ")
		b.WriteString(mq)
		b.WriteString("\n  rm -rf ")
		b.WriteString(sq)
		b.WriteString("\n")
	}
	for _, gp := range plan.MaskGuestPaths {
		// Owner-only FUSE can deny stat even to root. Detach the exact
		// mount in this private namespace without resolving it first.
		// Never start the session if masking fails.
		q := shellescape.Quote(gp)
		fmt.Fprintf(&b, "if findmnt -rn --nocanonicalize --mountpoint %s >/dev/null; then umount -cl -- %s; fi\n", q, q)
		fmt.Fprintf(&b, "mount -t tmpfs -o ro,size=4k,mode=0000 tmpfs %s\n", q)
	}
	return b.String()
}

// wrapProjectIsolationPlan isolates a guest session in a private mount
// namespace (`unshare -m`, `mount --make-rprivate /`), masks unrelated projects
// and sibling dirs inside mounted ancestor dirs, and drops back to the invoking
// UID with `--no-new-privs` so setuid `sudo` cannot escape the mount namespace.
// A single project still needs isolation from future mounts.
func wrapProjectIsolationPlan(plan projectIsolationPlan, command string) string {
	if plan.empty() {
		return command
	}
	enter := "set -eu\nmount --make-rprivate /\n" +
		projectMountMaskSetup(plan) +
		`exec setpriv --reuid="$SUDO_UID" --regid="$SUDO_GID" --init-groups --no-new-privs /bin/bash -c '` + accountNamespaceRunPayload + `'`
	return "exec env ROUTE_COMMAND=" + shellescape.Quote(command) +
		" sudo -n --preserve-env=ROUTE_COMMAND,HOME,USER,LOGNAME,TERM,COLORTERM unshare -m /bin/bash -c " + shellescape.Quote(enter)
}

// wrapProjectMountNamespace isolates a guest session in a private mount
// namespace masking maskGuestPaths before dropping root with --no-new-privs.
func wrapProjectMountNamespace(maskGuestPaths []string, command string) string {
	return wrapProjectIsolationPlan(projectIsolationPlan{MaskGuestPaths: maskGuestPaths}, command)
}

func (s *Server) sessionIsolationPlan(allowedHostPaths ...string) projectIsolationPlan {
	envDir := normalizeHostPath(s.environmentDir())
	s.mu.Lock()
	mounted := make([]string, 0, len(s.projectShares))
	for path := range s.projectShares {
		if normalizeHostPath(path) != envDir {
			mounted = append(mounted, path)
		}
	}
	s.mu.Unlock()
	if saved, err := s.projectPaths(); err == nil {
		for _, p := range saved {
			if !isClientMountPath(p) && normalizeHostPath(p) != envDir {
				mounted = append(mounted, p)
			}
		}
	}
	plan := buildProjectIsolationPlan(allowedHostPaths, mounted)
	if plan.PrivateMounts {
		plan.KnownShares = append(plan.KnownShares, guestPath(envDir))
		for _, path := range mounted {
			plan.KnownShares = append(plan.KnownShares, guestPath(path))
		}
	}
	return plan
}

func (s *Server) sessionMaskGuestPaths(allowedHostPaths ...string) []string {
	return s.sessionIsolationPlan(allowedHostPaths...).MaskGuestPaths
}
