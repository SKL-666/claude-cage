package cage

import (
	"context"
	"testing"
	"time"
)

func TestExitProbeTimeoutBudgetTiers(t *testing.T) {
	steady := exitProbeTimeoutForContext(context.Background())
	if steady < 5*time.Second || steady > 7*time.Second {
		t.Fatalf("steady exit probe timeout = %v, want 5s..7s", steady)
	}
	cold := exitProbeTimeoutForContext(WithColdStartProbe(context.Background()))
	if cold < 12*time.Second || cold > 15*time.Second {
		t.Fatalf("cold-start exit probe timeout = %v, want 12s..15s", cold)
	}
	if cold <= steady {
		t.Fatalf("cold timeout (%v) must exceed steady timeout (%v)", cold, steady)
	}
	if IsColdStartProbe(context.Background()) || !IsColdStartProbe(WithColdStartProbe(context.Background())) {
		t.Fatal("IsColdStartProbe mismatch")
	}
}
