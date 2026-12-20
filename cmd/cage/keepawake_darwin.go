//go:build darwin

package main

import (
	"context"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/keepawake"
)

// startCLIKeepAwake prevents macOS user-idle system sleep (while still allowing
// display sleep) during an active headless CLI invocation, automatically
// releasing on low battery (<20%) or when the returned release func is called.
func startCLIKeepAwake(parent context.Context) func() {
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
