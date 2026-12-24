package cage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestSetupInstallsDisplayGovernorInEmptyPrefix(t *testing.T) {
	skipGuestScriptOnWindows(t)
	const dir = "/usr/local/libexec"
	const mkdir = "sudo install -d -m 0755 " + dir + "\n"
	const write = "sudo tee " + dir + "/display-governor >/dev/null <<'CAGE_DISPLAY_GOVERNOR'\n"
	const chmod = "sudo chmod 0755 " + dir + "/display-governor\n"
	setup := DefaultConfig().SetupScript()
	before, rest, found := strings.Cut(setup, write)
	if !found {
		t.Fatal("the first install script does not write the display governor")
	}
	body, _, found := strings.Cut(rest, chmod)
	if !found {
		t.Fatal("the first install script does not set the display governor permissions")
	}
	// Run the display governor installation from SetupScript with an empty prefix.
	commands := "sudo() { \"$@\"; }\n"
	if strings.Contains(before, mkdir) {
		commands += strings.ReplaceAll(mkdir, dir, `"$TEST_LIBEXEC"`)
	}
	commands += strings.ReplaceAll(write, dir+"/display-governor", `"$TEST_LIBEXEC/display-governor"`)
	commands += body + strings.ReplaceAll(chmod, dir+"/display-governor", `"$TEST_LIBEXEC/display-governor"`)
	libexec := filepath.Join(t.TempDir(), "libexec")
	cmd := exec.Command("bash", "-e", "-c", commands)
	cmd.Env = append(os.Environ(), "TEST_LIBEXEC="+libexec)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install display governor: %v\n%s", err, out)
	}
	path := filepath.Join(libexec, "display-governor")
	if data, err := os.ReadFile(path); err != nil || string(data) != displayGovernor+"\n" {
		t.Fatal("the display governor was not installed byte for byte", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("the display governor was not executable", err)
	}
}

func TestGuestStartMissingToolRecovery(t *testing.T) {
	skipGuestScriptOnWindows(t)
	for _, tool := range []string{"Xtigervnc", "openbox"} {
		t.Run(tool, func(t *testing.T) {
			// Simulate installed commands without running guest services on the host.
			script := `command() {
  if [[ "$1" == -v ]]; then [[ "$2" != "$MISSING_TOOL" ]]; else builtin command "$@"; fi
}
sudo() { echo 'unexpected privileged action' >&2; exit 91; }
` + guestStart
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "MISSING_TOOL="+tool, "WORKBENCH_HEADLESS=0")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "Missing "+tool) {
				t.Fatalf("missing tool did not stop startup: %v %s", err, out)
			}
			if !strings.Contains(string(out), "older base") || strings.Contains(string(out), "--reset") {
				t.Fatal("missing tool must not prompt disk destruction")
			}
		})
	}
}

func TestGuestStartHeadlessDefaultSkipsX11AndBrowser(t *testing.T) {
	skipGuestScriptOnWindows(t)
	if !strings.Contains(guestStart, `WORKBENCH_HEADLESS="${WORKBENCH_HEADLESS:-1}"`) {
		t.Fatal("guest-start.sh must default to headless mode")
	}
	if !strings.Contains(guestStart, "sudo systemctl stop browser-session browser-window-manager browser-display") {
		t.Fatal("headless startup must keep display/browser services stopped")
	}
	if !strings.Contains(guestServices, "HOST=127.0.0.1") || !strings.Contains(guestServices, "SERVER_PORT=3001") || !strings.Contains(guestServices, "auth.db") {
		t.Fatal("guest-services.sh must configure local-only web-workbench on 127.0.0.1:3001 with auth.db")
	}
	if !strings.Contains(guestServices, `exec "$bin" --port 3001`) || strings.Contains(guestServices, `exec "$bin" --host`) {
		t.Fatal("CloudCLI expects HOST in the environment, not a --host argument")
	}
	if strings.Contains(guestServices, "0.0.0.0") {
		t.Fatal("guest-services.sh must not bind web-workbench to 0.0.0.0")
	}
}

func TestWebWorkbenchOwnerOnlyProjectIsolation(t *testing.T) {
	_, script, ok := strings.Cut(guestServices, "for mp in mask_lines:")
	mask, rest, found := strings.Cut(script, "active_proj = guest_home")
	if !ok || !found || strings.Contains(mask, "isdir(mp)") || !strings.Contains(mask, `run(["mount", "-t", "tmpfs"`) {
		t.Fatal("a FUSE mount inaccessible to root must still be masked")
	}
	if strings.Contains(rest, "os.chdir(proj)") || !strings.Contains(rest, `"/usr/local/libexec/web-workbench-start", active_proj`) || !strings.Contains(rest, `cd -- "$1" || exit 76`) {
		t.Fatal("the guest user must enter the project after dropping privileges")
	}
}
