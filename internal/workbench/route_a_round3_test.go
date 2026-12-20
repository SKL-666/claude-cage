package workbench

import (
	"context"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/rjeczalik/notify"
)

func TestFastWakeRenewalAuthorizesAndPreservesBaselineExpiry(t *testing.T) {
	baseTime := time.Now().Add(-2 * time.Minute)
	now := time.Now()
	required := []string{
		"egress_policy", "proxy_transport", "dns_transport", "guest_settings",
		"browser_settings", "filesystem_boundary", "management_boundary",
		"fail_closed", "udp_policy", "ipv6_policy", "exit_consistency",
	}
	refreshed := map[string]bool{
		"guest_settings": true, "browser_settings": true,
		"proxy_transport": true, "dns_transport": true, "exit_consistency": true,
	}
	checks := make([]cage.SafetyCheck, 0, len(required))
	for _, id := range required {
		ts := baseTime
		if refreshed[id] {
			ts = now
		}
		checks = append(checks, cage.SafetyCheck{
			ID:        id,
			State:     cage.CheckPassed,
			Critical:  true,
			Evidence:  "ok",
			CheckedAt: ts,
		})
	}
	report := cage.SafetyReport{
		Policy:            cage.SafetyPolicyVersion,
		ID:                "fast-1",
		RunID:             "run-1",
		CheckID:           "chk-1",
		Configuration:     "cfg-1",
		CreatedAt:         now,
		FastRenewal:       true,
		BaselineCreatedAt: baseTime,
		Checks:            checks,
	}
	if err := report.Authorizes("run-1", "cfg-1", now); err != nil {
		t.Fatalf("valid fast-wake renewal must authorize: %v", err)
	}
	// Baseline older than 24h must be rejected with ErrReportExpired.
	expired := report
	expired.BaselineCreatedAt = now.Add(-cage.SafetyReportLifetime - time.Minute)
	if err := expired.Authorizes("run-1", "cfg-1", now); err != cage.ErrReportExpired {
		t.Fatalf("expired fast-wake baseline = %v, want ErrReportExpired", err)
	}
	// EffectiveExpiry must be anchored to BaselineCreatedAt.
	wantExp := baseTime.Add(cage.SafetyReportLifetime)
	if !report.EffectiveExpiry().Equal(wantExp) {
		t.Fatalf("EffectiveExpiry = %v, want %v", report.EffectiveExpiry(), wantExp)
	}

	// Verify notifyWake wakes BOTH safety and network channels.
	s := testServer(t)
	safetyCh := s.wakeSafetySignal()
	networkCh := s.wakeNetworkSignal()
	s.notifyWake()
	select {
	case <-safetyCh:
	default:
		t.Fatal("notifyWake did not wake safety loop")
	}
	select {
	case <-networkCh:
	default:
		t.Fatal("notifyWake did not wake network loop")
	}
	_ = desktopclient.ConnectionHeader
}

func TestProjectFileWatcherMaxWaitAndFastClose(t *testing.T) {
	ch := make(chan notify.EventInfo, 64)
	ctx, cancel := context.WithCancel(context.Background())
	w := &projectFileWatcher{
		root:   t.TempDir(),
		events: ch,
		ctx:    ctx,
		cancel: cancel,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	flushed := make(chan struct{}, 1)
	go w.loop(200*time.Millisecond, func(c context.Context, _ []string) {
		select {
		case flushed <- struct{}{}:
		default:
		}
		<-c.Done()
	})
	// Close promptly cancels the in-flight callback instead of waiting 5s.
	w.events <- &fakeEventInfo{path: w.root + "/a.go"}
	select {
	case <-flushed:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not flush event")
	}
	start := time.Now()
	w.close()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("watcher close took %v, expected prompt cancellation", elapsed)
	}
}

type fakeEventInfo struct{ path string }

func (f *fakeEventInfo) Event() notify.Event { return notify.Write }
func (f *fakeEventInfo) Path() string        { return f.path }
func (f *fakeEventInfo) Sys() any            { return nil }
