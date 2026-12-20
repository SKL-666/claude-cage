package workbench

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rjeczalik/notify"
)

const (
	projectWatchDebounce = 100 * time.Millisecond
	projectWatchMaxWait  = 500 * time.Millisecond
)

var projectWatchIgnoredDirs = map[string]bool{
	"node_modules": true,
	".venv":        true,
	"venv":         true,
	"target":       true,
	".next":        true,
	".cache":       true,
	"dist":         true,
	"build":        true,
	"__pycache__":  true,
}

// projectWatchShouldIgnore filters out high-frequency build/VCS noise so host
// FSEvents cache invalidation stays lightweight without spamming the guest.
func projectWatchShouldIgnore(root, eventPath string) bool {
	rel, err := filepath.Rel(root, eventPath)
	if err != nil {
		rel = eventPath
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." || rel == "" {
		return false
	}
	base := filepath.Base(rel)
	if base == ".DS_Store" || strings.HasPrefix(base, ".cage-mount-probe-") {
		return true
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		if projectWatchIgnoredDirs[part] {
			return true
		}
		if part == ".git" && i+1 < len(parts) {
			next := parts[i+1]
			if next == "objects" || next == "logs" || next == "index.lock" {
				return true
			}
		}
	}
	return false
}

// projectFileWatcher watches a reverse-sshfs host project tree using native
// macOS FSEvents (via rjeczalik/notify) and coalesces changes over a 100ms
// debounce window before triggering targeted guest cache invalidation.
type projectFileWatcher struct {
	root     string
	events   chan notify.EventInfo
	ctx      context.Context
	cancel   context.CancelFunc
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func startProjectFileWatcher(root string, debounce time.Duration, invalidate func(context.Context, []string)) (*projectFileWatcher, error) {
	if debounce <= 0 {
		debounce = projectWatchDebounce
	}
	events := make(chan notify.EventInfo, 64)
	if err := notify.Watch(filepath.Join(root, "..."), events, notify.Write, notify.Create, notify.Remove, notify.Rename); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &projectFileWatcher{
		root:   root,
		events: events,
		ctx:    ctx,
		cancel: cancel,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	go w.loop(debounce, invalidate)
	return w, nil
}

func (w *projectFileWatcher) loop(debounce time.Duration, invalidate func(context.Context, []string)) {
	defer close(w.done)
	var timer *time.Timer
	var timerCh <-chan time.Time
	var firstDirtyAt time.Time
	dirty := map[string]struct{}{}
	flush := func() {
		if len(dirty) == 0 {
			return
		}
		paths := make([]string, 0, len(dirty))
		for p := range dirty {
			paths = append(paths, p)
		}
		clear(dirty)
		firstDirtyAt = time.Time{}
		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		invalidate(ctx, paths)
		cancel()
	}
	maxWait := projectWatchMaxWait
	if maxWait < debounce {
		maxWait = debounce * 5
	}
	for {
		select {
		case <-w.stopCh:
			if timer != nil {
				timer.Stop()
			}
			return
		case ev, ok := <-w.events:
			if !ok {
				if timer != nil {
					timer.Stop()
				}
				return
			}
			p := ev.Path()
			if projectWatchShouldIgnore(w.root, p) {
				continue
			}
			now := time.Now()
			if firstDirtyAt.IsZero() {
				firstDirtyAt = now
			}
			dirty[filepath.Dir(p)] = struct{}{}
			wait := debounce
			if elapsed := now.Sub(firstDirtyAt); elapsed >= maxWait {
				wait = 0
			} else if remaining := maxWait - elapsed; remaining < wait {
				wait = remaining
			}
			if wait == 0 {
				if timer != nil {
					timer.Stop()
					timer = nil
					timerCh = nil
				}
				flush()
				continue
			}
			if timer == nil {
				timer = time.NewTimer(wait)
				timerCh = timer.C
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(wait)
			}
		case <-timerCh:
			timerCh = nil
			timer = nil
			flush()
		}
	}
}

func (w *projectFileWatcher) close() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		w.cancel()
		notify.Stop(w.events)
		close(w.stopCh)
	})
	<-w.done
}
