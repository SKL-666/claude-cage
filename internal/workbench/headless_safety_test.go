package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
)

func headlessGuestObservation(t *testing.T, s *Server, browserActive *bool, proxyEnv []string) guestObservation {
	t.Helper()
	cfg, err := loadConfig(s.configPath)
	if err != nil {
		t.Fatal(err)
	}
	generated, loadable := true, true
	confined := true
	resolverCount := 1
	offset := 0
	return guestObservation{
		TZ: cfg.Timezone, SystemTimezone: cfg.Timezone, Lang: cfg.Locale, LCAll: cfg.Locale,
		LocaleValid: true, LocaleGenerated: &generated, LocaleLoadable: &loadable,
		UTCOffsetExpected: &offset, UTCOffsetActual: &offset, UTCOffsetSystem: &offset,
		BrowserServiceActive: browserActive,
		ProxyEnvPresent:      proxyEnv,
		Resolvers:            resolverObservation{Count: &resolverCount, Confined: &confined},
	}
}

func TestMonitorSafetySkipsBrowserProbeWhenHeadlessInactive(t *testing.T) {
	s, gate := tabOpenMonitorServer(t)
	browserRequests := attachBrowserFixture(t, s, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "browser down", http.StatusServiceUnavailable)
	})
	inactive := false
	obs := headlessGuestObservation(t, s, &inactive, nil)
	s.safetyProbeControl = func(context.Context, string) ([]byte, error) {
		return json.Marshal(obs)
	}

	s.mu.Lock()
	s.safety.VerifiedAt = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	s.monitorSafetyWithProbe(func(context.Context, cage.Config) (string, error) { return "8.8.8.8", nil })

	if got := browserRequests.Load(); got != 0 {
		t.Fatalf("headless monitor called browser probe %d times, want 0", got)
	}
	if status := gate.Status(); status.Mode != cage.GateOpen {
		t.Fatalf("headless monitor closed gate unexpectedly: %+v", status)
	}
}

func TestMonitorSafetyClosesGateOnLeakedGuestProxyEnvInHeadlessMode(t *testing.T) {
	s, gate := tabOpenMonitorServer(t)
	inactive := false
	obs := headlessGuestObservation(t, s, &inactive, []string{"HTTP_PROXY"})
	s.safetyProbeControl = func(context.Context, string) ([]byte, error) {
		return json.Marshal(obs)
	}

	s.mu.Lock()
	s.safety.VerifiedAt = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	s.monitorSafetyWithProbe(func(context.Context, cage.Config) (string, error) { return "8.8.8.8", nil })

	if status := gate.Status(); status.Mode != cage.GateClosed {
		t.Fatalf("gate stayed open despite leaked HTTP_PROXY env var: %+v", status)
	}
}

func TestMonitorSafetyRunsBrowserProbeWhenBrowserServiceActive(t *testing.T) {
	s, gate := tabOpenMonitorServer(t)
	browserRequests := attachBrowserFixture(t, s, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "browser unavailable", http.StatusServiceUnavailable)
	})
	active := true
	obs := headlessGuestObservation(t, s, &active, nil)
	s.safetyProbeControl = func(context.Context, string) ([]byte, error) {
		return json.Marshal(obs)
	}

	s.mu.Lock()
	s.safety.VerifiedAt = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	s.monitorSafetyWithProbe(func(context.Context, cage.Config) (string, error) { return "8.8.8.8", nil })

	if got := browserRequests.Load(); got == 0 {
		t.Fatal("active browser service must trigger browserObservation")
	}
	if status := gate.Status(); status.Mode != cage.GateClosed {
		t.Fatalf("failing active browser must close gate, got %+v", status)
	}
}

func TestSharedClipboardDisabledByDefault(t *testing.T) {
	s := testServer(t)
	s.ready = true

	req := httptest.NewRequest("GET", "/api/clipboard", nil)
	rec := httptest.NewRecorder()
	s.sharedClipboard(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /api/clipboard default status = %d, want 403", rec.Code)
	}

	reqPost := httptest.NewRequest("POST", "/api/clipboard/files", nil)
	recPost := httptest.NewRecorder()
	s.clipboardArchive(recPost, reqPost)
	if recPost.Code != http.StatusForbidden {
		t.Fatalf("POST /api/clipboard/files default status = %d, want 403", recPost.Code)
	}
}

func TestMonitorSafetyChecksNonMainBrowsersInHeadlessMode(t *testing.T) {
	s, gate := tabOpenMonitorServer(t)
	inactive := false
	obs := headlessGuestObservation(t, s, &inactive, nil)
	obs.BrowserServiceState = "inactive"
	obs.AccountBrowserUnits = []string{"desktop-0123456789abcdef01234567.service"}
	obs.AccountBrowserProcesses = []browserProcessObservation{
		{PID: 4242, Comm: "firefox-esr", ProxyEnvPresent: []string{"HTTPS_PROXY"}},
	}
	s.safetyProbeControl = func(context.Context, string) ([]byte, error) {
		return json.Marshal(obs)
	}
	s.mu.Lock()
	s.safety.VerifiedAt = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	s.monitorSafetyWithProbe(func(context.Context, cage.Config) (string, error) { return "8.8.8.8", nil })
	if status := gate.Status(); status.Mode != cage.GateClosed {
		t.Fatalf("leaked proxy env in account browser must close gate, got %+v", status)
	}

	// Unknown main browser state must require browser probe even if bool is false.
	obsUnknown := headlessGuestObservation(t, s, &inactive, nil)
	obsUnknown.BrowserServiceState = "unknown"
	if !browserProbeRequired(obsUnknown) {
		t.Fatal("unknown browser_service_state must require browser probe")
	}
}
