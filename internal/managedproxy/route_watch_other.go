//go:build !darwin

package managedproxy

import "sync/atomic"

var routeWatchGen atomic.Uint64

// StartRouteWatcher is a no-op outside macOS.
func StartRouteWatcher() {}

func currentRouteGeneration() uint64 {
	return routeWatchGen.Load()
}

func notifyRouteChange() {
	routeWatchGen.Add(1)
}

// SubscribeRouteChanges is a no-op outside macOS.
func SubscribeRouteChanges() (<-chan struct{}, func()) {
	return nil, func() {}
}
