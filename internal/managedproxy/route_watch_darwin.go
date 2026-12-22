//go:build darwin

package managedproxy

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"golang.org/x/sys/unix"
)

var (
	routeWatchOnce sync.Once
	routeWatchGen  atomic.Uint64
	routeWatchMu   sync.Mutex
	routeWatchSubs = map[uint64]chan struct{}{}
	routeWatchSeq  uint64
)

// StartRouteWatcher starts the process-wide macOS PF_ROUTE kernel socket
// listener once. Keeping startup explicit avoids spawning raw-syscall goroutines
// inside testing/synctest bubbles while ensuring production daemons receive
// instant interface and routing invalidations.
func StartRouteWatcher() {
	routeWatchOnce.Do(func() {
		fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, unix.AF_UNSPEC)
		if err != nil {
			diagnostics.Log("warn", "proxy", fmt.Sprintf("AF_ROUTE socket unavailable; falling back to polling: %v", err))
			return
		}
		go func() {
			defer unix.Close(fd)
			buf := make([]byte, 4096)
			for {
				n, err := unix.Read(fd, buf)
				if err != nil {
					if err == unix.EINTR {
						continue
					}
					return
				}
				if n <= 0 {
					continue
				}
				notifyRouteChange()
			}
		}()
	})
}

func currentRouteGeneration() uint64 {
	return routeWatchGen.Load()
}

func notifyRouteChange() {
	routeWatchGen.Add(1)
	routeWatchMu.Lock()
	for _, ch := range routeWatchSubs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	routeWatchMu.Unlock()
}

// SubscribeRouteChanges returns a channel that receives a non-blocking signal
// whenever macOS emits a PF_ROUTE interface or routing table change event.
func SubscribeRouteChanges() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	routeWatchMu.Lock()
	routeWatchSeq++
	id := routeWatchSeq
	routeWatchSubs[id] = ch
	routeWatchMu.Unlock()
	return ch, func() {
		routeWatchMu.Lock()
		delete(routeWatchSubs, id)
		routeWatchMu.Unlock()
	}
}
