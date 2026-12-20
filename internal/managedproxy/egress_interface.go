package managedproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var (
	trustedUtunPattern = regexp.MustCompile(`^utun[0-9]+$`)
)

// NormalizeTrustedUtunInterfaces parses an optional comma-separated allowlist
// of macOS utun interfaces (e.g. "utun4,utun5"). Empty keeps all utun
// interfaces excluded by default.
func NormalizeTrustedUtunInterfaces(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if !trustedUtunPattern.MatchString(name) {
			return nil, fmt.Errorf("受信任 utun 白名单包含无效网卡名 %q（仅允许 utun<数字>）", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// NormalizeLocalUpstreamProxy validates an optional explicit host-local
// controlled upstream proxy endpoint ("127.0.0.1:<port>"). Empty returns 0.
func NormalizeLocalUpstreamProxy(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil || host != "127.0.0.1" {
		return 0, fmt.Errorf("本地受控上游代理仅允许显式 127.0.0.1:<port> 格式：%q", raw)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("本地受控上游代理端口无效：%q", raw)
	}
	return port, nil
}

// egressInterfacePreferenceFile is the profile preference file. The proxy
// core is started from the workbench and from `cage proxy-start`, so both
// read the same setting instead of keeping a second copy.
const egressInterfacePreferenceFile = "workbench.json"

const maxEgressInterfaceName = 256

var (
	errEgressPreferenceUnreadable = errors.New("无法读取出口网卡设置，外网保持关闭")
	errEgressPreferenceInvalid    = errors.New("出口网卡设置无效，外网保持关闭")
	errEgressNameInvalid          = errors.New("出口网卡名称无效。请从列表中选择，或改回自动")
	errHostNICUnreadable          = errors.New("无法读取主机网卡，外网保持关闭")

	// automaticInterface chooses the uplink when the setting is automatic.
	// Tests replace it; production stays on PhysicalInterface.
	automaticInterface = PhysicalInterface

	listPhysicalNames = physicalNames
)

// HostNIC is one host interface the egress setting can offer.
type HostNIC struct {
	Name string `json:"name"`
	Up   bool   `json:"up"`
	IPv4 bool   `json:"ipv4"`
}

type egressNICFailure int

const (
	egressNICOK egressNICFailure = iota
	egressNICMissing
	egressNICDisabled
	egressNICNoIPv4
	egressNICUnusable
)

// NormalizeEgressInterface maps the stored setting to the automatic choice
// or a single interface name. Even a NIC named "auto" is a manual choice.
func NormalizeEgressInterface(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	if strings.TrimSpace(name) != name || len(name) > maxEgressInterfaceName || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n") {
		return "", errEgressNameInvalid
	}
	return name, nil
}

// ChooseEgressInterface applies one egress NIC setting. An empty selection
// uses automatic. Any other name must exist, be up, and have a routable
// IPv4 address. A failed manual choice is returned as an error and is never
// replaced with another NIC.
func ChooseEgressInterface(ctx context.Context, selected string, automatic func(context.Context) (string, error)) (string, error) {
	return ChooseEgressInterfaceWithOptions(ctx, selected, nil, automatic)
}

func ChooseEgressInterfaceWithOptions(ctx context.Context, selected string, trustedUtun []string, automatic func(context.Context) (string, error)) (string, error) {
	name, err := NormalizeEgressInterface(selected)
	if err != nil {
		return "", err
	}
	if name == "" {
		return automatic(ctx)
	}
	return requireEgressInterfaceWithOptions(ctx, name, trustedUtun)
}

// EgressInterface is the interface the proxy core must bind for profile.
func EgressInterface(ctx context.Context, profile string) (string, error) {
	selected, trustedUtun, _, err := readProfileNetworkPreferences(profile)
	if err != nil {
		return "", err
	}
	return ChooseEgressInterfaceWithOptions(ctx, selected, trustedUtun, automaticInterface)
}

func isTrustedNonFakeIPUtun(iface net.Interface, trustedUtun []string) bool {
	if runtime.GOOS != "darwin" || len(trustedUtun) == 0 || !slices.Contains(trustedUtun, iface.Name) {
		return false
	}
	addresses, err := netInterfaceAddrs(iface)
	if err != nil {
		return false
	}
	hasRealIPv4 := false
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil {
			continue
		}
		ip := prefix.Addr().Unmap()
		if !ip.Is4() {
			continue
		}
		if fakeIPPrefix.Contains(ip) {
			return false
		}
		if !ip.IsLinkLocalUnicast() && !ip.IsLoopback() && !ip.IsUnspecified() {
			hasRealIPv4 = true
		}
	}
	return hasRealIPv4
}

// Resolve case on Windows before checking hardware eligibility.
func requireEgressInterface(ctx context.Context, name string) (string, error) {
	return requireEgressInterfaceWithOptions(ctx, name, nil)
}

func requireEgressInterfaceWithOptions(ctx context.Context, name string, trustedUtun []string) (string, error) {
	ifaces, err := listNetInterfaces()
	if err != nil {
		return "", errHostNICUnreadable
	}
	iface, found := matchHostInterface(name, ifaces, runtime.GOOS == "windows")
	if !found {
		return "", egressNICError(name, egressNICMissing)
	}
	if kind := classifyHostNIC(iface); kind != egressNICOK {
		return "", egressNICError(iface.Name, kind)
	}
	if isTrustedNonFakeIPUtun(iface, trustedUtun) {
		return iface.Name, nil
	}
	physical, err := listPhysicalNames(ctx, []net.Interface{iface})
	if err != nil {
		return "", err
	}
	if !physical[iface.Name] {
		return "", egressNICError(iface.Name, egressNICUnusable)
	}
	return iface.Name, nil
}

// ListHostNICs offers only the same hardware that a manual binding accepts.
func ListHostNICs(ctx context.Context) ([]HostNIC, error) {
	return ListHostNICsWithOptions(ctx, nil)
}

// ListHostNICsWithOptions includes physical host NICs plus any explicitly
// allowlisted non-fake-IP macOS utun interfaces.
func ListHostNICsWithOptions(ctx context.Context, trustedUtun []string) ([]HostNIC, error) {
	ifaces, err := listNetInterfaces()
	if err != nil {
		return nil, errHostNICUnreadable
	}
	physical, err := listPhysicalNames(ctx, ifaces)
	if err != nil {
		return nil, err
	}
	out := []HostNIC{}
	for _, iface := range ifaces {
		allowedTrusted := isTrustedNonFakeIPUtun(iface, trustedUtun)
		if (!physical[iface.Name] && !allowedTrusted) || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if name, err := NormalizeEgressInterface(iface.Name); err != nil || name == "" {
			continue
		}
		out = append(out, HostNIC{
			Name: iface.Name,
			Up:   iface.Flags&net.FlagUp != 0 && iface.Flags&net.FlagRunning != 0,
			IPv4: routableIPv4(iface),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func readEgressInterfacePreference(profile string) (string, error) {
	selected, _, _, err := readProfileNetworkPreferences(profile)
	return selected, err
}

func readAllowedLoopbackPort(profile string) (int, error) {
	_, _, port, err := readProfileNetworkPreferences(profile)
	return port, err
}

func readProfileNetworkPreferences(profile string) (egress string, trustedUtun []string, localUpstreamPort int, err error) {
	if profile == "" {
		return "", nil, 0, nil
	}
	data, readErr := os.ReadFile(filepath.Join(profile, egressInterfacePreferenceFile))
	if errors.Is(readErr, os.ErrNotExist) {
		return "", nil, 0, nil
	}
	if readErr != nil || len(data) > 1<<20 {
		return "", nil, 0, errEgressPreferenceUnreadable
	}
	var prefs struct {
		EgressInterface       string `json:"egress_interface"`
		TrustedUtunInterfaces string `json:"trusted_utun_interfaces"`
		LocalUpstreamProxy    string `json:"local_upstream_proxy"`
	}
	if json.Unmarshal(data, &prefs) != nil {
		return "", nil, 0, errEgressPreferenceInvalid
	}
	egress, err = NormalizeEgressInterface(prefs.EgressInterface)
	if err != nil {
		return "", nil, 0, err
	}
	trustedUtun, err = NormalizeTrustedUtunInterfaces(prefs.TrustedUtunInterfaces)
	if err != nil {
		return "", nil, 0, err
	}
	localUpstreamPort, err = NormalizeLocalUpstreamProxy(prefs.LocalUpstreamProxy)
	if err != nil {
		return "", nil, 0, err
	}
	return egress, trustedUtun, localUpstreamPort, nil
}

func matchHostInterface(name string, ifaces []net.Interface, foldCase bool) (net.Interface, bool) {
	var folded []net.Interface
	for _, iface := range ifaces {
		if iface.Name == name {
			return iface, true
		}
		if foldCase && strings.EqualFold(iface.Name, name) {
			folded = append(folded, iface)
		}
	}
	if len(folded) == 1 {
		return folded[0], true
	}
	return net.Interface{}, false
}

func classifyHostNIC(iface net.Interface) egressNICFailure {
	if iface.Flags&net.FlagLoopback != 0 {
		return egressNICUnusable
	}
	if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagRunning == 0 {
		return egressNICDisabled
	}
	if !routableIPv4(iface) {
		return egressNICNoIPv4
	}
	return egressNICOK
}

func routableIPv4(iface net.Interface) bool {
	addresses, err := netInterfaceAddrs(iface)
	if err != nil {
		return false
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && !ip.IsLinkLocalUnicast() && !ip.IsLoopback() && !ip.IsUnspecified() {
			return true
		}
	}
	return false
}

func egressNICError(name string, kind egressNICFailure) error {
	switch kind {
	case egressNICMissing:
		return fmt.Errorf("所选出口网卡（%s）不存在，外网保持关闭。请在设置中重新选择或改回自动；Cage 不会改用其他网卡", name)
	case egressNICDisabled:
		return fmt.Errorf("所选出口网卡（%s）未启用，外网保持关闭。请启用该网卡，或在设置中重新选择或改回自动；Cage 不会改用其他网卡", name)
	case egressNICNoIPv4:
		return fmt.Errorf("所选出口网卡（%s）没有可用的 IPv4 地址，外网保持关闭。请为该网卡配置 IPv4，或在设置中重新选择或改回自动；Cage 不会改用其他网卡", name)
	default:
		return fmt.Errorf("所选出口网卡（%s）不能作为出口，外网保持关闭。请在设置中重新选择或改回自动；Cage 不会改用其他网卡", name)
	}
}
