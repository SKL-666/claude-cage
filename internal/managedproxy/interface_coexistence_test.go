package managedproxy

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDarwinPhysicalInterfaceCacheAndRouteInvalidation(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin physical interface cache test")
	}
	oldNet, oldRoute, oldNWI, oldIfaces, oldAddrs, oldTTL := runDarwinNetworksetup, runDarwinRoute, runDarwinScutilNWI, listNetInterfaces, netInterfaceAddrs, darwinPhysicalCacheTTL
	t.Cleanup(func() {
		runDarwinNetworksetup, runDarwinRoute, runDarwinScutilNWI, listNetInterfaces, netInterfaceAddrs, darwinPhysicalCacheTTL = oldNet, oldRoute, oldNWI, oldIfaces, oldAddrs, oldTTL
		InvalidatePhysicalInterfaceCache()
	})
	darwinPhysicalCacheTTL = time.Minute
	calls := 0
	runDarwinNetworksetup = func(context.Context) ([]byte, error) {
		calls++
		return []byte("Hardware Port: Wi-Fi\nDevice: en0\n"), nil
	}
	runDarwinRoute = func(context.Context) ([]byte, error) {
		return []byte("interface: en0\n"), nil
	}
	runDarwinScutilNWI = func(context.Context) ([]byte, error) {
		return []byte("IPv4 network interface information\n  en0 : flags 0x5\n    reach 0x00000002 (Reachable)\n"), nil
	}
	listNetInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Name: "en0", Flags: net.FlagUp | net.FlagRunning}}, nil
	}
	netInterfaceAddrs = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)}}, nil
	}
	InvalidatePhysicalInterfaceCache()

	got1, err := PhysicalInterface(context.Background())
	if err != nil || got1 != "en0" {
		t.Fatalf("first call: %q %v", got1, err)
	}
	got2, err := PhysicalInterface(context.Background())
	if err != nil || got2 != "en0" {
		t.Fatalf("second cached call: %q %v", got2, err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 subprocess fork due to cache hit, got %d", calls)
	}

	// Route change invalidates cache immediately.
	InvalidatePhysicalInterfaceCache()
	got3, err := PhysicalInterface(context.Background())
	if err != nil || got3 != "en0" {
		t.Fatalf("post-invalidation call: %q %v", got3, err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 subprocess forks after invalidation, got %d", calls)
	}
}

func TestDarwinPhysicalInterfaceRetriesOnceOnTransientTimeout(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin retry test")
	}
	oldNet, oldRoute, oldNWI, oldIfaces, oldAddrs, oldRetry := runDarwinNetworksetup, runDarwinRoute, runDarwinScutilNWI, listNetInterfaces, netInterfaceAddrs, darwinProbeRetryDelay
	t.Cleanup(func() {
		runDarwinNetworksetup, runDarwinRoute, runDarwinScutilNWI, listNetInterfaces, netInterfaceAddrs, darwinProbeRetryDelay = oldNet, oldRoute, oldNWI, oldIfaces, oldAddrs, oldRetry
		InvalidatePhysicalInterfaceCache()
	})
	darwinProbeRetryDelay = time.Millisecond
	attempts := 0
	runDarwinNetworksetup = func(context.Context) ([]byte, error) {
		return []byte("Hardware Port: Wi-Fi\nDevice: en0\n"), nil
	}
	runDarwinRoute = func(context.Context) ([]byte, error) {
		return []byte("interface: en0\n"), nil
	}
	runDarwinScutilNWI = func(ctx context.Context) ([]byte, error) {
		attempts++
		if attempts == 1 {
			return nil, context.DeadlineExceeded
		}
		return []byte("IPv4 network interface information\n  en0 : flags 0x5\n    reach 0x00000002 (Reachable)\n"), nil
	}
	// Make first attempt time out via probeCtx cancellation simulation? Wait:
	// darwinPhysicalInterfaceOnce checks probeCtx.Err() == DeadlineExceeded.
	// Verify transient retry triggers when probeCtx exceeds its deadline or error wraps DeadlineExceeded.
	listNetInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{{Name: "en0", Flags: net.FlagUp | net.FlagRunning}}, nil
	}
	netInterfaceAddrs = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)}}, nil
	}
	InvalidatePhysicalInterfaceCache()
	got, err := PhysicalInterface(context.Background())
	if err != nil || got != "en0" {
		t.Fatalf("expected transient retry to succeed with en0, got %q %v", got, err)
	}
	if attempts != 2 {
		t.Fatalf("expected exactly 2 scutil attempts (initial + 1 fast retry), got %d", attempts)
	}
	if !IsTransientInterfaceProbeError(errTransientInterfaceProbe) {
		t.Fatal("IsTransientInterfaceProbeError must recognize errTransientInterfaceProbe")
	}
}

func TestLoopbackUpstreamExemptionAndLoopbackBinding(t *testing.T) {
	raw := []byte("mixed-port: 17890\nproxies:\n  - name: local-hop2\n    type: socks5\n    server: 127.0.0.1\n    port: 17897\n")

	// Default (allowedPort=0): strictly rejected with ErrLocalProxyNode.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	boundDefault, err := BindInterface(raw, "en0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, boundDefault, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := BoundInterface(path); err != ErrLocalProxyNode {
		t.Fatalf("default BoundInterface = %v, want ErrLocalProxyNode", err)
	}
	if BindingMatches(path, "en0") {
		t.Fatal("default BindingMatches must reject loopback node")
	}

	// Explicit opt-in for 127.0.0.1:17897: node binds loopback (lo0/lo) and matches.
	boundOptIn, err := BindInterfaceWithOptions(raw, "en0", 17897)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(boundOptIn), "interface-name: "+loopbackInterfaceName()) {
		t.Fatalf("expected loopback interface binding %q in:\n%s", loopbackInterfaceName(), boundOptIn)
	}
	if err := os.WriteFile(path, boundOptIn, 0600); err != nil {
		t.Fatal(err)
	}
	if iface, err := BoundInterfaceWithOptions(path, 17897); err != nil || iface != "en0" {
		t.Fatalf("opt-in BoundInterfaceWithOptions = %q %v, want en0 nil", iface, err)
	}
	if !BindingMatchesWithOptions(path, "en0", 17897) {
		t.Fatal("opt-in BindingMatchesWithOptions failed")
	}
	// Wrong port is still rejected!
	if _, err := BoundInterfaceWithOptions(path, 17898); err != ErrLocalProxyNode {
		t.Fatalf("mismatched port must still fail with ErrLocalProxyNode, got %v", err)
	}
}

func TestTrustedUtunAllowlistDefaultOffAndRejectsFakeIP(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin utun allowlist test")
	}
	oldIfaces, oldAddrs, oldPhysical := listNetInterfaces, netInterfaceAddrs, listPhysicalNames
	t.Cleanup(func() { listNetInterfaces, netInterfaceAddrs, listPhysicalNames = oldIfaces, oldAddrs, oldPhysical })

	listPhysicalNames = func(context.Context, []net.Interface) (map[string]bool, error) {
		return map[string]bool{"en0": true}, nil
	}
	listNetInterfaces = func() ([]net.Interface, error) {
		return []net.Interface{
			{Name: "en0", Flags: net.FlagUp | net.FlagRunning},
			{Name: "utun4", Flags: net.FlagUp | net.FlagRunning},
			{Name: "utun9", Flags: net.FlagUp | net.FlagRunning},
		}, nil
	}
	netInterfaceAddrs = func(iface net.Interface) ([]net.Addr, error) {
		switch iface.Name {
		case "utun4":
			return []net.Addr{&net.IPNet{IP: net.IPv4(10, 200, 0, 2), Mask: net.CIDRMask(24, 32)}}, nil
		case "utun9":
			// Clash Fake-IP TUN range must NEVER be allowed even if listed.
			return []net.Addr{&net.IPNet{IP: net.IPv4(198, 18, 0, 1), Mask: net.CIDRMask(16, 32)}}, nil
		default:
			return []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)}}, nil
		}
	}

	// Default (no allowlist): utun4 is rejected.
	if _, err := ChooseEgressInterfaceWithOptions(context.Background(), "utun4", nil, PhysicalInterface); err == nil {
		t.Fatal("utun4 must be rejected by default")
	}
	// Explicitly allowlisted non-FakeIP utun4: accepted.
	if got, err := ChooseEgressInterfaceWithOptions(context.Background(), "utun4", []string{"utun4"}, PhysicalInterface); err != nil || got != "utun4" {
		t.Fatalf("allowlisted utun4 = %q %v, want utun4 nil", got, err)
	}
	// Fake-IP utun9: STILL rejected even if listed in allowlist!
	if _, err := ChooseEgressInterfaceWithOptions(context.Background(), "utun9", []string{"utun9"}, PhysicalInterface); err == nil {
		t.Fatal("Fake-IP utun9 must remain rejected even when allowlisted")
	}
	// Invalid allowlist names rejected.
	if _, err := NormalizeTrustedUtunInterfaces("en0"); err == nil {
		t.Fatal("non-utun name in trusted_utun_interfaces must be rejected")
	}
	if _, err := NormalizeLocalUpstreamProxy("0.0.0.0:7897"); err == nil {
		t.Fatal("0.0.0.0 in local_upstream_proxy must be rejected")
	}
}
