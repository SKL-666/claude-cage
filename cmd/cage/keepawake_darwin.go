//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/containerenv"
	"github.com/Lee-xeo/Claude-Cage/internal/keepawake"
)

func cliInstanceDir(profile string) string {
	if containerenv.Configured(profile) {
		return filepath.Join(profile, "state", "container", "environment")
	}
	return filepath.Join(profile, "state", "lima", cage.InstanceName(profile, cage.EnvironmentDir(profile)))
}

const cliKeepAwakeIdleTimeout = 5 * time.Minute

func shouldHoldCLIKeepAwake(lowBattery bool, batteryErr error, startedAt, now, lastActivity time.Time, gateOK bool) bool {
	if batteryErr != nil || lowBattery {
		return false
	}
	if gateOK && !lastActivity.IsZero() && now.Sub(startedAt) >= cliKeepAwakeIdleTimeout && now.Sub(lastActivity) >= cliKeepAwakeIdleTimeout {
		return false
	}
	return true
}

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

		startedAt := time.Now()
		check := func() {
			probeCtx, probeCancel := context.WithTimeout(ctx, 3*time.Second)
			low, err := keepawake.LowBattery(probeCtx)
			probeCancel()
			var lastActivity time.Time
			gateOK := false
			if err == nil && !low {
				if client, gateErr := cage.OpenGateClient(cliInstanceDir(profile)); gateErr == nil {
					gCtx, gCancel := context.WithTimeout(ctx, 2*time.Second)
					if st, stErr := client.Status(gCtx); stErr == nil {
						lastActivity = st.LastActivity
						gateOK = true
					}
					gCancel()
				}
			}
			if !shouldHoldCLIKeepAwake(low, err, startedAt, time.Now(), lastActivity, gateOK) {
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
