package workbench

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
)

func pendingProbeServer(t *testing.T) (*Server, *cage.EgressGate) {
	t.Helper()
	s, g := appliedProxyHealthServer(t)
	g.Close("upstream unavailable")
	s.publishGate(g.Status())
	s.scheduleNetworkRecovery(g.Status())
	s.safety.lastVerifiedExitIP = "8.8.8.8"
	s.safety.lastVerifiedRunID = g.Status().RunID
	s.safety.lastVerifiedConfig = g.Status().Configuration
	writeResourcePressure(t, s, false, false)
	if err := s.runNetworkRecovery(s.recovery, func() error { return errors.New("outage") }); err == nil {
		t.Fatal("expected failure")
	}
	return s, g
}

func TestRecoveryProbeOnlyAdvancesFullRecheck(t *testing.T) {
	s, g := pendingProbeServer(t)
	next := s.recovery.Next
	calls := 0
	probe := func(ctx context.Context, cfg cage.Config, seq int) (string, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded probe")
		}
		return "8.8.8.8", nil
	}
	s.probeRecovery(t.Context(), probe)
	if calls != 0 || !s.recovery.Next.Equal(next) {
		t.Fatal("immediate poll bypassed backoff")
	}
	s.recovery.probeAfter = time.Now().Add(-time.Second)
	s.probeRecovery(t.Context(), probe)
	if calls != 1 || s.recovery.Next.After(time.Now()) || s.recovery.Attempts != 1 || g.Status().Mode != cage.GateClosed || s.recovery.fastWake {
		t.Fatal("must advance only the pending full check")
	}
	if err := s.runNetworkRecovery(s.recovery, func() error { return errors.New("still unsafe") }); err == nil {
		t.Fatal("check failed")
	}
	if time.Until(s.recovery.Next) < 59*time.Second || time.Until(s.recovery.probeAfter) < 4*time.Minute || g.Status().Mode != cage.GateClosed {
		t.Fatal("failed early check shortened backoff")
	}
}

func TestRecoveryProbeRejectsStaleOrUnsafeSignal(t *testing.T) {
	for _, tc := range []string{"pause", "new-epoch", "wrong-exit", "timeout", "busy", "core-down", "pressure", "changed-config", "cancel", "near-deadline"} {
		t.Run(tc, func(t *testing.T) {
			s, g := pendingProbeServer(t)
			s.recovery.probeAfter = time.Now().Add(-time.Second)
			switch tc {
			case "busy":
				s.setJobForTest(Job{Running: true})
			case "core-down":
				s.recovery.coreUnavailable = true
			case "pressure":
				s.recovery.pressureBackoff = true
			case "changed-config":
				cfg, _ := loadConfig(s.configPath)
				cfg.ProxyRevision = "changed"
				if err := writePrivate(s.configPath, cfg); err != nil {
					t.Fatal(err)
				}
			case "near-deadline":
				s.recovery.Next = time.Now().Add(2 * time.Second)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			next := s.recovery.Next
			calls := 0
			probe := func(context.Context, cage.Config, int) (string, error) {
				calls++
				switch tc {
				case "pause":
					s.mu.Lock()
					s.networkPaused = true
					s.safety.pauseVersion++
					s.mu.Unlock()
				case "new-epoch":
					g.Close("new closure")
				case "wrong-exit":
					return "1.1.1.1", nil
				case "timeout":
					return "", context.DeadlineExceeded
				case "cancel":
					cancel()
				}
				return "8.8.8.8", nil
			}
			s.probeRecovery(ctx, probe)
			s.probeRecovery(ctx, probe)
			want := 1
			switch tc {
			case "busy", "core-down", "pressure", "changed-config", "near-deadline":
				want = 0
			}
			if calls != want || !s.recovery.Next.Equal(next) || g.Status().Mode != cage.GateClosed {
				t.Fatalf("calls=%d want %d or unsafe transition", calls, want)
			}
		})
	}
}

func TestRecoveryProbeLongOutage(t *testing.T) {
	s, g := pendingProbeServer(t)
	for i, want := range []int{10, 15, 20, 25, 30, 35, 40, 45, 45, 45} {
		if got := recoveryProbeInterval(i + 1); got != time.Duration(want)*time.Second {
			t.Fatal("unexpected interval", got)
		}
		next := s.recovery.Next
		s.recovery.probeAfter = time.Now().Add(-time.Second)
		calls := 0
		for range 20 {
			s.probeRecovery(t.Context(), func(_ context.Context, _ cage.Config, seq int) (string, error) {
				calls++
				if seq != i {
					t.Fatal("wrong rotation")
				}
				return "", context.DeadlineExceeded
			})
		}
		if calls != 1 || s.recovery.Next != next || s.recovery.Attempts != i+1 || g.Status().Mode != cage.GateClosed {
			t.Fatal("probe burst or full retry changed")
		}
		if err := s.runNetworkRecovery(s.recovery, func() error { return errors.New("still unavailable") }); err == nil {
			t.Fatal("expected failure")
		}
		if delta := time.Until(s.recovery.Next) - time.Duration(min(300, 15<<(i+2)))*time.Second; delta > 0 || delta < -time.Second {
			t.Fatal("unexpected backoff", delta)
		}
	}
}
