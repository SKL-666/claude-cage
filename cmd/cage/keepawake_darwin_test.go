//go:build darwin

package main

import (
	"errors"
	"testing"
	"time"
)

func TestShouldHoldCLIKeepAwake(t *testing.T) {
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if shouldHoldCLIKeepAwake(true, nil, base, base.Add(time.Minute), base, true) {
		t.Fatal("low battery must pause keepawake")
	}
	if shouldHoldCLIKeepAwake(false, errors.New("pmset failed"), base, base.Add(time.Minute), base, true) {
		t.Fatal("battery error must pause keepawake")
	}
	if !shouldHoldCLIKeepAwake(false, nil, base, base.Add(10*time.Minute), time.Time{}, false) {
		t.Fatal("unreachable gate must keep existing keepawake behavior")
	}
	if !shouldHoldCLIKeepAwake(false, nil, base, base.Add(10*time.Minute), time.Time{}, true) {
		t.Fatal("zero LastActivity must keep keepawake held")
	}
	if !shouldHoldCLIKeepAwake(false, nil, base, base.Add(4*time.Minute), base.Add(-10*time.Minute), true) {
		t.Fatal("startup grace period under 5m must keep keepawake held")
	}
	if shouldHoldCLIKeepAwake(false, nil, base, base.Add(5*time.Minute), base, true) {
		t.Fatal("idle >= 5m after startup >= 5m must release keepawake")
	}
	if !shouldHoldCLIKeepAwake(false, nil, base, base.Add(6*time.Minute), base.Add(2*time.Minute), true) {
		t.Fatal("recent activity within 5m must re-hold keepawake")
	}
}
