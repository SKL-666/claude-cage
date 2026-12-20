package managedproxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalUpstreamProxyConsistentAcrossProfileHelpers(t *testing.T) {
	profile := t.TempDir()
	// Authorized loopback port 7897 in workbench.json.
	if err := os.WriteFile(filepath.Join(profile, "workbench.json"), []byte(`{"local_upstream_proxy":"127.0.0.1:7897"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := Store{
		Selected: "node-loop",
		Port:     17890,
		Auth:     "tok",
		Sources: []Source{{
			ID: "s1",
			Nodes: []Node{
				{ID: "node-loop", Name: "loop", Type: "http", Config: map[string]any{"name": "loop", "type": "http", "server": "127.0.0.1", "port": 7897}},
				{ID: "node-other", Name: "other", Type: "http", Config: map[string]any{"name": "other", "type": "http", "server": "127.0.0.1", "port": 9999}},
			},
		}},
	}
	blocked := s.BlockedNodesForProfile(profile)
	if blocked["node-loop"] != "" {
		t.Fatalf("authorized loopback node must not be blocked: %v", blocked)
	}
	if blocked["node-other"] == "" {
		t.Fatalf("unauthorized loopback node must remain blocked: %v", blocked)
	}
	if _, err := s.ResolveRouteForProfile(profile); err != nil {
		t.Fatalf("ResolveRouteForProfile failed for authorized node: %v", err)
	}
	if err := s.SetRouteHopsForProfile(profile, []RouteHop{{NodeID: "node-loop"}}); err != nil {
		t.Fatalf("SetRouteHopsForProfile failed for authorized node: %v", err)
	}
	// Base default-deny methods (port 0) must still reject loopback nodes.
	if _, err := s.ResolveRoute(); !errors.Is(err, ErrLocalProxyNode) {
		t.Fatalf("default ResolveRoute must reject loopback node, got %v", err)
	}
	// Unauthorized port must be rejected even with profile set.
	sBad := s
	sBad.Selected = "node-other"
	if _, err := sBad.ResolveRouteForProfile(profile); !errors.Is(err, ErrLocalProxyNode) {
		t.Fatalf("ResolveRouteForProfile must reject unauthorized port, got %v", err)
	}
	// CheckInterfaceBinding path must pass profile-aware boundFn and matchesFn.
	cfgPath := filepath.Join(Dir(profile), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := s.runtimeWithSocketAndLoopback(filepath.Join(profile, "mihomo.sock"), 7897)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = BindInterfaceWithOptions(raw, "en0", 7897)
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(cfgPath, raw); err != nil {
		t.Fatal(err)
	}
	if err := checkInterfaceBindingWith(context.Background(), cfgPath, func(context.Context) (string, error) {
		return "en0", nil
	}, func(p string) (string, error) {
		return BoundInterfaceWithOptions(p, 7897)
	}, func(p, iface string) bool {
		return BindingMatchesWithOptions(p, iface, 7897)
	}); err != nil {
		t.Fatalf("checkInterfaceBindingWith rejected authorized loopback binding: %v", err)
	}
}
