package workbench

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/controlapi"
	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/exitpolicy"
)

func TestEffectiveClaudeDefaultModeAndPreservation(t *testing.T) {
	if got := controlapi.EffectiveClaudeDefaultMode(""); got != "acceptEdits" {
		t.Fatalf("empty mode = %q, want acceptEdits", got)
	}
	if got := controlapi.EffectiveClaudeDefaultMode("bypassPermissions"); got != "bypassPermissions" {
		t.Fatalf("bypass mode = %q, want bypassPermissions", got)
	}
	view := settingsView(cage.DefaultConfig(), Preferences{ClaudeDefaultMode: ""})
	if view.ClaudeDefaultModeEffective != "acceptEdits" {
		t.Fatalf("effective view mode = %q, want acceptEdits", view.ClaudeDefaultModeEffective)
	}

	s := testServer(t)
	s.preferences.ClaudeDefaultMode = "bypassPermissions"
	s.preferences.EnableAgentKitMount = true
	s.preferences.AgentKitAgentsMD = "/tmp/AGENTS.md"
	s.preferences.ProjectMountMode = "virtiofs"
	s.preferences.TrustedUtunInterfaces = "utun4"
	s.preferences.LocalUpstreamProxy = "127.0.0.1:7897"

	// Partial JSON payload omitting Route A fields must preserve existing values.
	partial := `{"dns_url":"https://1.1.1.1/dns-query","timezone":"America/Los_Angeles","locale":"en_US.UTF-8","browser_language":"en-US","keyboard":"mac"}`
	req := httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewBufferString(partial))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	v, ok := s.proposed(w, req)
	if !ok {
		t.Fatalf("proposed rejected partial payload: %d %s", w.Code, w.Body.String())
	}
	if v.Preferences.ClaudeDefaultMode != "bypassPermissions" ||
		!v.Preferences.EnableAgentKitMount ||
		v.Preferences.ProjectMountMode != "virtiofs" ||
		v.Preferences.TrustedUtunInterfaces != "utun4" ||
		v.Preferences.LocalUpstreamProxy != "127.0.0.1:7897" {
		t.Fatalf("partial save dropped Route A preferences: %+v", v.Preferences)
	}

	// Explicitly clearing claude_default_mode to "" resets effective mode to acceptEdits.
	reset := `{"dns_url":"https://1.1.1.1/dns-query","timezone":"America/Los_Angeles","locale":"en_US.UTF-8","browser_language":"en-US","keyboard":"mac","claude_default_mode":""}`
	req2 := httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewBufferString(reset))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	v2, ok := s.proposed(w2, req2)
	if !ok {
		t.Fatalf("proposed rejected reset payload: %d %s", w2.Code, w2.Body.String())
	}
	if v2.Preferences.ClaudeDefaultMode != "" || controlapi.EffectiveClaudeDefaultMode(v2.Preferences.ClaudeDefaultMode) != "acceptEdits" {
		t.Fatalf("explicit clear did not reset effective mode: %+v", v2.Preferences)
	}
}

func TestRouteABlocksHostCommandsEnableAndGrant(t *testing.T) {
	s := testServer(t)
	s.origin = "http://127.0.0.1:1"
	s.preferences.HostPluginsOff = desktopclient.HostCommandsPlugin
	for _, body := range []string{
		`{"plugin":"commands","on":true}`,
		`{"plugin":"commands","always":true}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/host-tools", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", s.origin)
		req.AddCookie(&http.Cookie{Name: s.endpoint().CookieName() + "-desktop", Value: desktopclient.TrustedViewProof(s.token)})
		// Give trusted local window header via host tools test helper if applicable;
		// check server rejects with 403 either way.
		w := httptest.NewRecorder()
		s.setHostTools(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("body %s: got HTTP %d (%s), want 403", body, w.Code, w.Body.String())
		}
	}
	// Legacy grant file with plugin:commands must never enable commands in Route A view.
	if err := s.hostGrantStore().Grant(desktopclient.HostGrantPlugin+desktopclient.HostCommandsPlugin, desktopclient.HostCommandsPermissions); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.profile, "workbench.json"), []byte(`{"host_tools":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.hostCommandsConflict = "检测到遗留授权"
	view := s.hostToolsView()
	if !view.HostCommandsBlocked || view.HostCommandsConflict == "" {
		t.Fatalf("expected conflict surfaced in hostToolsView: %+v", view)
	}
	if view.Plugins[0].Enabled || view.Plugins[0].Supported || view.Plugins[0].Loaded {
		t.Fatalf("built-in commands plugin must remain disabled/unsupported in Route A: %+v", view.Plugins[0])
	}
}

func TestEvaluateExitPolicyAcceptance(t *testing.T) {
	dyn := exitpolicy.Policy{Mode: "dynamic", Scope: "country", CountryCode: "US"}
	accDyn := evaluateExitPolicyAcceptance(dyn, map[string]string{"host": "1.2.3.4", "terminal": "1.2.3.5"}, false)
	if accDyn.StaticIPConfigured || accDyn.SamplesConsistent || accDyn.RouteAFixedIPVerified {
		t.Fatalf("dynamic differing IPs must NOT satisfy Route A fixed-IP acceptance: %+v", accDyn)
	}
	raw, _ := json.Marshal(accDyn)
	if !bytes.Contains(raw, []byte(`"route_a_fixed_ip_verified":false`)) {
		t.Fatalf("unexpected JSON: %s", raw)
	}

	stat := exitpolicy.Policy{Mode: "static", Scope: "ip", IP: "23.45.67.89", CountryCode: "US"}
	accStat := evaluateExitPolicyAcceptance(stat, map[string]string{"host": "23.45.67.89", "terminal": "23.45.67.89"}, false)
	if !accStat.StaticIPConfigured || !accStat.SamplesConsistent || !accStat.RouteAFixedIPVerified {
		t.Fatalf("static matching IPs without separate account routes must verify: %+v", accStat)
	}
	accSep := evaluateExitPolicyAcceptance(stat, map[string]string{"host": "23.45.67.89", "terminal": "23.45.67.89"}, true)
	if accSep.RouteAFixedIPVerified {
		t.Fatalf("separate account routes must prevent fixed-IP verified claim: %+v", accSep)
	}
}
