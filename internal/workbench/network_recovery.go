package workbench

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/desktopclient"
	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"github.com/Lee-xeo/Claude-Cage/internal/usererror"
)

type networkRecovery struct {
	RunID, Configuration string
	PauseVersion         uint64
	Epoch                uint64
	Next                 time.Time
	Attempts             int
	probeAfter           time.Time
	probeSequence        int
	coreUnavailable      bool
	coreRecoveryAdvanced bool
	pressureLogged       bool
	// pressureSince includes time already spent backing off after a failed
	// check under pressure. Do not add two full waits for the same failure.
	pressureSince time.Time
	// pressureGuest and pressureHost say which side the wait message names.
	pressureGuest bool
	pressureHost  bool
	// pressureBackoff is set when a full recheck fails while memory pressure
	// is current. The next attempt may run before Next once that pressure clears.
	pressureBackoff bool
	// reason records why the gate closed so handleSystemWake only enables
	// fastWake for post-sleep lease expirations, never arbitrary probe faults.
	reason string
	// fastWake marks a post-sleep lease expiry eligible for immediate
	// fault-drill-free fast renewal when config, NIC, and exit IP are unchanged.
	fastWake bool
}

const wakeRecoveryWindow = 60 * time.Second

func (s *Server) wakeSignal() <-chan struct{} {
	return s.wakeSafetySignal()
}

func (s *Server) wakeSafetySignal() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wakeSafetyNotify == nil {
		s.wakeSafetyNotify = make(chan struct{}, 1)
	}
	return s.wakeSafetyNotify
}

func (s *Server) wakeNetworkSignal() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wakeNetworkNotify == nil {
		s.wakeNetworkNotify = make(chan struct{}, 1)
	}
	return s.wakeNetworkNotify
}

func (s *Server) notifyWake() {
	s.mu.Lock()
	safetyCh := s.wakeSafetyNotify
	networkCh := s.wakeNetworkNotify
	legacyCh := s.wakeNotify
	s.mu.Unlock()
	for _, ch := range []chan struct{}{safetyCh, networkCh, legacyCh} {
		if ch == nil {
			continue
		}
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Server) isRecentWakeLocked(now time.Time) bool {
	return !s.safety.lastWakeAt.IsZero() && now.Sub(s.safety.lastWakeAt) <= wakeRecoveryWindow
}

// handleSystemWake marks a host wake event so any lease-expired gate skips the
// fixed 15s wait and attempts fast wake verification first.
func (s *Server) handleSystemWake(source string) {
	now := time.Now()
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.safety.lastWakeAt = now
	if s.recovery.RunID != "" && !s.networkPaused && s.recovery.Attempts == 0 && s.recovery.reason == "检查或监测授权已到期" {
		s.recovery.Next = now
		s.recovery.fastWake = true
	}
	s.mu.Unlock()
	diagnostics.Log("info", "network", "system wake observed ("+source+"); fast wake recovery armed")
	s.notifyWake()
}

func (s *Server) systemWake(w http.ResponseWriter, r *http.Request) {
	if !s.hasTrustedView(r) && !desktopclient.EqualSecret(r.Header.Get(hostCLIHeader), hostCLIProof(s.token)) {
		http.Error(w, "仅允许本机工作台或 CLI 触发唤醒通知", http.StatusForbidden)
		return
	}
	s.handleSystemWake("native_wake")
	jsonReply(w, map[string]bool{"ok": true})
}

// networkRecoveryPressureLimit bounds how long memory pressure postpones one
// recheck attempt: no longer than the longest regular retry interval. A host
// signal that stays set for hours, as the Windows free-memory ratio does with
// a running VM, then delays the recheck instead of preventing it.
const networkRecoveryPressureLimit = 5 * time.Minute

// Called with s.mu held. Reuse the ordinary network status text on every
// platform; no independent timer or cached permission is introduced.
func (s *Server) networkRecoveryMessageLocked(now time.Time) string {
	message, _, _ := s.networkRecoveryStatusLocked(now)
	return message
}

func (s *Server) networkRecoveryStatusLocked(now time.Time) (string, *time.Time, string) {
	r := s.recovery
	if r.RunID == "" || s.networkPaused || s.closing || s.safety.pauseVersion != r.PauseVersion || s.safety.Gate == nil || s.safety.Gate.RunID != r.RunID || s.safety.Gate.Configuration != r.Configuration || s.safety.Gate.Mode == cage.GateOpen {
		return "", nil, ""
	}
	if s.safety.Gate.Mode == cage.GateClosed && s.safety.Gate.Epoch != r.Epoch {
		return "", nil, "" // A newer closure must not promise this recovery will run.
	}
	job := s.jobs.snapshot()
	if s.safety.Gate.Mode != cage.GateClosed && (!job.Running || job.Kind != "network-recovery") {
		return "", nil, "" // A manual check owns the next transition.
	}
	if job.Running {
		if job.Kind == "network-recovery" {
			return "正在执行自动完整重检，通过后恢复联网", nil, ""
		}
		return "自动重检正在等待当前操作完成", nil, ""
	}
	if !s.ready {
		return "自动重检正在等待环境就绪", nil, ""
	}
	if r.coreUnavailable {
		return "自动重检正在等待内置代理就绪", nil, ""
	}
	if r.pressureLogged || r.pressureBackoff {
		message, wait := memoryWaitReason(r.pressureGuest, r.pressureHost)
		return message, nil, wait
	}
	if now.Before(r.Next) {
		seconds := (r.Next.Sub(now) + time.Second - 1) / time.Second
		return fmt.Sprintf("自动重检将在 %d 秒后尝试", seconds), &r.Next, ""
	}
	return "自动重检正在等待后台调度", nil, ""
}

func memoryWaitReason(guest, host bool) (string, string) {
	switch {
	case guest && host:
		return "自动重检正在等待客机和主机内存压力缓解，缓解后会继续检查", "both_memory"
	case guest:
		return "自动重检正在等待客机内存压力缓解，缓解后会继续检查", "guest_memory"
	case host:
		return "自动重检正在等待主机内存压力缓解，缓解后会继续检查", "host_memory"
	default:
		return "自动重检正在等待内存压力缓解", "memory"
	}
}

func (s *Server) scheduleNetworkRecovery(state cage.GateStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.networkPaused || s.closing || state.Mode != cage.GateClosed || state.Report == nil {
		return
	}
	now := time.Now()
	delay := 15 * time.Second
	fastWake := false
	if state.Reason == "检查或监测授权已到期" && s.isRecentWakeLocked(now) {
		delay = 0
		fastWake = true
	}
	s.recovery = networkRecovery{
		RunID:         state.RunID,
		Configuration: state.Configuration,
		Epoch:         state.Epoch,
		PauseVersion:  s.safety.pauseVersion,
		Next:          now.Add(delay),
		reason:        state.Reason,
		fastWake:      fastWake,
	}
	if fastWake {
		// The network loop may already have consumed the original wake.
		select {
		case s.wakeNetworkNotify <- struct{}{}:
		default:
		}
		diagnostics.Log("info", "network", "wake lease expiry detected; fast wake renewal scheduled immediately")
	} else {
		diagnostics.Log("warn", "network", "temporary monitoring failure; full recheck scheduled: "+state.Reason)
	}
}

func recoveryMatches(r networkRecovery, state cage.GateStatus, configuration string, paused bool, generation uint64) bool {
	return r.RunID != "" && !paused && generation == r.PauseVersion && state.RunID == r.RunID && state.Configuration == r.Configuration && configuration == r.Configuration && state.Epoch == r.Epoch && state.Mode == cage.GateClosed
}

func recoveryProbeInterval(attempts int) time.Duration {
	return time.Duration(min(45, 5+5*attempts)) * time.Second
}

// Called with s.mu held. A probe can only affect its original recovery.
func (s *Server) canProbeRecoveryLocked(r networkRecovery) bool {
	return s.recovery == r && !s.networkPaused && !s.closing && s.ready &&
		!s.jobs.snapshot().Running && s.safety.pauseVersion == r.PauseVersion
}

// probeRecovery runs serially in the network monitor, outside the lifecycle
// lock. No extra timers or goroutines, and no change to the scheduled retry
// on failure. The normal recovery path still validates the gate before use.
func (s *Server) probeRecovery(ctx context.Context, probe func(context.Context, cage.Config, int) (string, error)) {
	s.mu.Lock()
	r := s.recovery
	now := time.Now()
	if r.Attempts == 0 || r.probeAfter.IsZero() || now.Before(r.probeAfter) ||
		r.Next.Sub(now) <= 2*monitorRoundInterval || r.coreUnavailable || r.pressureBackoff || r.pressureLogged ||
		!s.canProbeRecoveryLocked(r) {
		s.mu.Unlock()
		return
	}
	expected := s.safety.lastVerifiedExitIP
	if s.safety.lastVerifiedConfig != r.Configuration || s.safety.lastVerifiedRunID != r.RunID {
		expected = ""
	}
	s.mu.Unlock()

	cfg, err := loadConfig(s.configPath)
	if err != nil || cfg.Fingerprint() != r.Configuration || cfg.RequireManagedProxy(s.profile) != nil {
		return
	}
	if cfg.ExitPolicy.Mode == "static" {
		expected = cfg.ExitPolicy.IP
	}
	if expected == "" || ctx.Err() != nil {
		return
	}
	client, err := s.gateClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	matches := func() bool {
		state, err := client.Status(ctx)
		return err == nil && recoveryMatches(r, state, cfg.Fingerprint(), false, r.PauseVersion)
	}
	if !matches() {
		return
	}
	s.mu.Lock()
	if !s.canProbeRecoveryLocked(r) {
		s.mu.Unlock()
		return
	}
	s.recovery.probeAfter = time.Now().Add(recoveryProbeInterval(r.Attempts))
	s.recovery.probeSequence++
	r = s.recovery
	s.mu.Unlock()

	ip, err := probe(ctx, cfg, r.probeSequence-1)
	if err != nil || ip != expected || ctx.Err() != nil || !matches() {
		return
	}
	current, err := loadConfig(s.configPath)
	if err != nil || current.Fingerprint() != r.Configuration || current.RequireManagedProxy(s.profile) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.canProbeRecoveryLocked(r) || ctx.Err() != nil || !time.Now().Before(r.Next) {
		return
	}
	s.recovery.Next = time.Now()
	// If full validation still fails, throttle further accelerations for this
	// incident without ever delaying its regular scheduled rechecks.
	s.recovery.probeAfter = s.recovery.Next.Add(5 * time.Minute)
	diagnostics.Log("info", "network", "expected proxy exit observed; advancing full recheck")
}

// Called with s.op held. Admission uses the ordinary job queue and never changes
// saved network intent. The worker rechecks after acquiring s.op as well.
func (s *Server) recoverNetwork() {
	s.mu.Lock()
	r := s.recovery
	closing, paused, ready, jobRunning := s.closing, s.networkPaused, s.ready, s.jobs.snapshot().Running
	s.mu.Unlock()
	if r.RunID == "" {
		return
	}
	timing := s.startMonitorTiming()
	defer s.recordMonitorTiming("recovery", timing)
	advanced := false
	switch {
	case closing || paused:
		timing.result = "cancelled"
		return
	case !ready:
		timing.result = "environment_not_ready"
		return
	case jobRunning:
		timing.result = "job_running"
		return
	case r.coreUnavailable:
		timing.result = "proxy_not_ready"
		return
	case time.Now().Before(r.Next):
		if !r.pressureBackoff || !s.memoryPressureCleared(r) {
			if r.pressureBackoff {
				timing.result = "memory_pressure"
			} else {
				timing.result = "retry_not_due"
			}
			return
		}
		advanced = true
		diagnostics.Log("info", "network", "memory pressure cleared; pending full recheck advanced")
	}
	// The resource manager refreshes UpdatedAt even when a sample fails.
	// Only a recent pressure measurement should postpone the full gate check.
	// A recheck already advanced because pressure cleared is not postponed again
	// by the same tick.
	resources, err := cage.ReadResourceStatus(s.instanceDir())
	guestPressure := resources.Pressure && time.Since(resources.ObservedAt) <= 10*time.Second
	if !advanced && err == nil && (guestPressure || resources.HostPressure) {
		s.mu.Lock()
		current := s.recovery == r
		logWait, waited := false, time.Duration(0)
		if current {
			logWait = !r.pressureLogged
			s.recovery.pressureLogged = true
			s.recovery.pressureGuest = guestPressure
			s.recovery.pressureHost = resources.HostPressure
			if r.pressureSince.IsZero() {
				s.recovery.pressureSince = time.Now()
			}
			waited = time.Since(s.recovery.pressureSince)
			r = s.recovery
		}
		s.mu.Unlock()
		if !current || waited < networkRecoveryPressureLimit {
			timing.result = "memory_pressure"
			if logWait {
				diagnostics.Log("info", "network", fmt.Sprintf("automatic recheck waiting for memory pressure to subside (guest=%t, host=%t) %s", guestPressure, resources.HostPressure, formatResourcePressure(resources, nil)))
			}
			return
		}
		diagnostics.Log("info", "network", fmt.Sprintf("automatic recheck no longer waits for memory pressure after %s (guest=%t, host=%t)", waited.Round(time.Second), guestPressure, resources.HostPressure))
	}
	recheck := s.runSafetyCheck
	if r.fastWake && r.Attempts == 0 {
		recheck = func() error { return s.runFastWakeOrFullSafetyCheck(r) }
	}
	_, _ = s.submitJob("network-recovery", func() error { return s.runNetworkRecovery(r, recheck) })
}

// memoryPressureCleared reports whether a recheck that failed under memory
// pressure can run now. A missing or stale sample is not evidence that the
// guest has recovered, and host pressure still holds the attempt.
func (s *Server) memoryPressureCleared(r networkRecovery) bool {
	resources, err := cage.ReadResourceStatus(s.instanceDir())
	// UpdatedAt stays fresh when a probe fails. Only a new guest sample can
	// show that pressure has actually cleared. An expired or missing sample
	// keeps the backoff, including while a backed-off probe cannot run.
	fresh := err == nil && !resources.ObservedAt.IsZero() && time.Since(resources.ObservedAt) <= 10*time.Second && time.Until(resources.ObservedAt) <= 5*time.Second
	if !fresh || resources.Pressure || resources.HostPressure {
		if fresh {
			s.mu.Lock()
			if s.recovery == r {
				s.recovery.pressureLogged = true
				s.recovery.pressureGuest = resources.Pressure
				s.recovery.pressureHost = resources.HostPressure
			}
			s.mu.Unlock()
		}
		return false
	}
	return true
}

func (s *Server) runNetworkRecovery(expected networkRecovery, recheck func() error) error {
	s.mu.Lock()
	stopped := s.closing || s.networkPaused || s.safety.pauseVersion != expected.PauseVersion
	// An obsolete job may only drop its own retry. A later closure can have
	// scheduled a newer one while this job waited in the queue.
	if stopped && s.recovery == expected {
		s.recovery = networkRecovery{}
	}
	s.mu.Unlock()
	if stopped {
		return context.Canceled
	}
	client, err := s.gateClient()
	if err != nil {
		return s.finishNetworkRecovery(expected, err)
	}
	ctx, cancel := context.WithTimeout(s.operationContext(), 5*time.Second)
	state, err := client.Status(ctx)
	cancel()
	if err != nil {
		return s.finishNetworkRecovery(expected, err)
	}
	cfg, err := loadConfig(s.configPath)
	if err != nil {
		return s.finishNetworkRecovery(expected, err)
	}
	s.mu.Lock()
	valid := !s.closing && s.recovery == expected && recoveryMatches(expected, state, cfg.Fingerprint(), s.networkPaused, s.safety.pauseVersion)
	if !valid && s.recovery == expected {
		s.recovery = networkRecovery{}
	}
	s.mu.Unlock()
	if !valid {
		return context.Canceled
	}
	if err := s.operationContext().Err(); err != nil {
		return err
	}
	s.setMessage("正在重新检查环境与出口，通过后自动恢复联网…")
	err = recheck()
	return s.finishNetworkRecovery(expected, err)
}

func (s *Server) finishNetworkRecovery(expected networkRecovery, err error) error {
	// A failed full check changes the gate epoch. Keep that exact epoch for the
	// next attempt, while preserving user/configuration changes as cancellation.
	var current cage.GateStatus
	if err != nil {
		if client, e := s.gateClient(); e == nil {
			ctx, cancel := context.WithTimeout(s.lifetimeContext(), 3*time.Second)
			current, _ = client.Status(ctx)
			cancel()
		}
	}
	guestPressure, hostPressure := false, false
	if resources, readErr := cage.ReadResourceStatus(s.instanceDir()); readErr == nil {
		guestPressure = resources.Pressure && time.Since(resources.ObservedAt) <= 10*time.Second
		hostPressure = resources.HostPressure
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recovery != expected {
		return err
	}
	if err == nil || s.closing || s.networkPaused || s.safety.pauseVersion != expected.PauseVersion || errors.Is(err, context.Canceled) || errors.Is(err, cage.ErrObservationSuperseded) {
		s.recovery = networkRecovery{}
		return err
	}
	if current.RunID != "" {
		if current.RunID != expected.RunID || current.Configuration != expected.Configuration || current.Mode != cage.GateClosed {
			s.recovery = networkRecovery{}
			return err
		}
		s.recovery.Epoch = current.Epoch
	}
	s.recovery.Attempts++
	delay := time.Duration(min(300, 15<<min(s.recovery.Attempts, 5))) * time.Second
	now := time.Now()
	s.recovery.Next = now.Add(delay)
	// A failed accelerated check may indicate a persistent non-network
	// failure. Never replace a longer probe cooldown with a shorter delay.
	if due := now.Add(recoveryProbeInterval(s.recovery.Attempts)); due.After(s.recovery.probeAfter) {
		s.recovery.probeAfter = due
	}
	s.recovery.pressureLogged = false
	s.recovery.pressureSince = time.Time{}
	s.recovery.pressureBackoff = guestPressure || hostPressure
	if s.recovery.pressureBackoff {
		s.recovery.pressureSince = now
	}
	s.recovery.pressureGuest = guestPressure
	s.recovery.pressureHost = hostPressure
	// Show the latest full-check failure rather than the initial monitoring
	// error, which may describe a different missing sample by this point.
	s.safety.monitorError = diagnostics.Redact(usererror.Display("自动完整重检", err, "等待下一次重检；仍失败时导出诊断包。").Error())
	if s.safety.interruption == nil {
		s.safety.interruption = &networkInterruption{runID: expected.RunID, configuration: expected.Configuration}
	}
	s.recordInterruptionCheckLocked(s.safety.interruption, s.safety.monitorError, s.recovery.Next)
	diagnostics.Log("warn", "network", fmt.Sprintf("automatic recheck attempt %d failed; next attempt in %s", s.recovery.Attempts, delay))
	return err
}
