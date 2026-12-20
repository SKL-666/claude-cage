//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/keepawake"
)

func cliKeepAwakeEnabled(profile string) bool {
	if profile == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(profile, "agent-awake.json"))
	if err != nil {
		return false
	}
	var prefs struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(data, &prefs); err != nil {
		return false
	}
	return prefs.Enabled
}

// startCLIKeepAwake honors the user's opt-in agent-awake.json preference
// (default OFF) and prevents macOS user-idle system sleep during an active CLI
// invocation, automatically releasing on low battery (<20%) or exit.
func startCLIKeepAwake(parent context.Context, profile string) func() {
	if !cliKeepAwakeEnabled(profile) {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var holdCancel context.CancelFunc
		var holdDone chan struct{}
		stopHold := func() {
			if holdCancel != nil {
				holdCancel()
				<-holdDone
				holdCancel, holdDone = nil, nil
			}
		}
		defer stopHold()

		check := func() {
			probeCtx, probeCancel := context.WithTimeout(ctx, 3*time.Second)
			low, err := keepawake.LowBattery(probeCtx)
			probeCancel()
			if err != nil || low {
				stopHold()
				return
			}
			if holdCancel == nil {
				hCtx, hCancel := context.WithCancel(ctx)
				hDone := make(chan struct{})
				holdCancel, holdDone = hCancel, hDone
				go func() {
					defer close(hDone)
					keepawake.Run(hCtx, func(keepawake.State) {})
				}()
			}
		}
		check()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				check()
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
