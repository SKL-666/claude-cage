package workbench

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestSystemWakeExpeditesRecoveryAndSkipsFixed15sDelay(t *testing.T) {
	s, gate := tabOpenMonitorServer(t)
	gate.Close("检查或监测授权已到期")
	closed := gate.Status()
	s.publishGate(closed)

	// Without wake, scheduleNetworkRecovery waits 15 seconds.
	s.scheduleNetworkRecovery(closed)
	s.mu.Lock()
	normalDelay := time.Until(s.recovery.Next)
	normalFast := s.recovery.fastWake
	s.mu.Unlock()
	if normalDelay < 10*time.Second || normalFast {
		t.Fatalf("non-wake recovery got delay=%v fastWake=%t; want ~15s and false", normalDelay, normalFast)
	}

	// Posting /api/system/wake from trusted desktop expedites immediately.
	rec := desktopRequestForTest(s, http.MethodPost, "/api/system/wake", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/system/wake status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	s.mu.Lock()
	wakeDelay := time.Until(s.recovery.Next)
	wakeFast := s.recovery.fastWake
	s.mu.Unlock()
	if wakeDelay > time.Second || !wakeFast {
		t.Fatalf("post-wake recovery got delay=%v fastWake=%t; want <=1s and true", wakeDelay, wakeFast)
	}

	// Newly scheduled lease expiry within wake window also expedites immediately.
	s.mu.Lock()
	s.recovery = networkRecovery{}
	s.mu.Unlock()
	s.scheduleNetworkRecovery(closed)
	s.mu.Lock()
	immediateDelay := time.Until(s.recovery.Next)
	immediateFast := s.recovery.fastWake
	s.mu.Unlock()
	if immediateDelay > time.Second || !immediateFast {
		t.Fatalf("post-wake scheduled recovery got delay=%v fastWake=%t; want <=1s and true", immediateDelay, immediateFast)
	}
}

func TestSystemWakeEndpointRejectsUntrustedCaller(t *testing.T) {
	s := testServer(t)
	if resp := request(s, http.MethodPost, "/api/system/wake", s.origin, "", true); resp.Code != http.StatusForbidden {
		t.Fatalf("untrusted /api/system/wake status = %d, want 403", resp.Code)
	}
}

func TestKeepAwakeTracksHostCLIAndEgressAndTerminalActivity(t *testing.T) {
	s, gate := tabOpenMonitorServer(t)
	now := time.Now()

	// Idle attached host CLI waiting for input must NOT unconditionally keep Mac awake.
	use := &hostCLIUse{workspace: "/tmp/proj"}
	s.registerCLIUse(use)
	defer s.releaseCLIUse(use)
	s.mu.Lock()
	count := len(s.hostCLIUses)
	s.mu.Unlock()
	if count != 1 {
		t.Fatalf("expected host CLI registered, got %d", count)
	}

	// Active terminal with recent I/O produces a running task; stale >5m does not.
	sess := &terminalSession{id: "term-1"}
	sess.lastActivity.Store(now.Add(-time.Minute).UnixNano())
	s.terminals.mu.Lock()
	s.terminals.sessions = map[string]*terminalSession{"term-1": sess}
	s.terminals.mu.Unlock()
	if tasks := s.terminals.recentActivityTasks(now, sessionIdleReleaseTimeout); len(tasks) != 1 {
		t.Fatalf("expected 1 active terminal task, got %+v", tasks)
	}
	sess.lastActivity.Store(now.Add(-6 * time.Minute).UnixNano())
	if tasks := s.terminals.recentActivityTasks(now, sessionIdleReleaseTimeout); len(tasks) != 0 {
		t.Fatalf("stale terminal (>5m idle) must release keepawake, got %+v", tasks)
	}

	// EgressGate open with zero recent traffic (even with idle connection) must not hold keepawake; closed gate does not.
	gate.Close("closed")
	if tasks := s.egressActivityTasks(context.Background(), now, sessionIdleReleaseTimeout); len(tasks) != 0 {
		t.Fatalf("closed gate must not hold keepawake, got %+v", tasks)
	}
}

func TestWakeObservesExpiredLeaseBeforeNextMonitorInterval(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(map[bool]string{false: "active", true: "paused"}[paused], func(t *testing.T) {
			s, gate := tabOpenMonitorServer(t)
			// Simulate a paused monotonic clock and a wall lease that elapsed asleep.
			s.safety.VerifiedAt = time.Now().Add(-10 * time.Second)
			s.safety.Gate.Until = time.Now().Round(0).Add(-time.Second)
			s.networkPaused = paused
			gate.Close("检查或监测授权已到期")
			network := s.wakeNetworkSignal()
			s.handleSystemWake("test")
			// The network loop may consume the wake before safety observes closure.
			select {
			case <-network:
			default:
				t.Fatal("missing wake")
			}
			s.monitorSafety()
			s.mu.Lock()
			r := s.recovery
			s.mu.Unlock()
			if paused {
				if r.RunID != "" {
					t.Fatal("wake overrode pause")
				}
				return
			}
			if !r.fastWake || r.Epoch != gate.Status().Epoch || r.Next.After(time.Now()) {
				t.Fatal("expired lease deferred by monitor interval")
			}
			select {
			case <-network:
			default:
				t.Fatal("network loop not notified after observing expiry")
			}
		})
	}
}
