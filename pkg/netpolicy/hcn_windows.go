//go:build windows

package netpolicy

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Microsoft/hcsshim/hcn"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// Priority bands for Windows HCN v2 Host (WFP) ACL rules (lower = higher priority).
// Note: Windows HCN requires ACL rule priorities to be >= 100 (values < 100 fail with 0x803B000D).
const (
	priorityHostFwd    uint16 = 140
	priorityDNSAllow   uint16 = 150
	priorityDNSBlock   uint16 = 160
	priorityDeny       uint16 = 200
	priorityAllow      uint16 = 300
	priorityDefaultAct uint16 = 500
)

// EndpointHandle tracks a container's HCN v2 endpoint, namespace, and optional DNS interceptor binding.
type EndpointHandle struct {
	EndpointID  string
	NamespaceID string
	EndpointIP  string
	GatewayIP   string
	Policy      *types.NetworkPolicy

	endpoint    *hcn.HostComputeEndpoint
	mgr         *Manager
	interceptor *DNSInterceptor
	useDNS      bool

	mu               sync.Mutex
	allowedIPs       map[string]bool
	allowedHostPorts map[uint16]bool
	appliedPolicies  []hcn.EndpointPolicy
	isHyperV         bool
	hvNextAllowWt    int
	hvNextInboundWt  int
}

// Release unregisters the container from the DNS interceptor and deletes its HCN namespace & endpoint.
func (h *EndpointHandle) Release() error {
	if h == nil {
		return nil
	}
	if h.interceptor != nil && h.EndpointIP != "" {
		h.interceptor.UnregisterContainer(h.EndpointIP)
	}
	var firstErr error
	if h.NamespaceID != "" {
		if ns, err := hcn.GetNamespaceByID(h.NamespaceID); err == nil {
			if err := ns.Delete(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if h.EndpointID != "" {
		if h.isHyperV {
			invalidateHyperVPortCache(h.EndpointID)
		}
		if ep, err := hcn.GetEndpointByID(h.EndpointID); err == nil {
			if err := ep.Delete(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// ApplyHyperVPortACLs attaches Stateful Hyper-V Extended Port ACLs to the UVM's vSwitch port.
// Must be called after the HCN endpoint has been attached to the Utility VM (attachHCNToUVM)
// so the Msvm_EthernetPortAllocationSettingData exists in root\virtualization\v2.
func (h *EndpointHandle) ApplyHyperVPortACLs() error {
	if h == nil || h.Policy == nil || h.Policy.Mode == types.NetworkModeNone {
		return nil
	}
	h.mu.Lock()
	h.isHyperV = true
	rules, nextAllowWt := buildInitialHyperVPortACLs(h.Policy, h.GatewayIP, h.useDNS)
	h.hvNextAllowWt = nextAllowWt
	h.hvNextInboundWt = hvWeightInboundStart
	h.mu.Unlock()

	return applyHyperVExtendedPortACLs(h.EndpointID, rules)
}

// AllowHostPortForward permits the host NAT gateway to reach containerPort over TCP
// (including return traffic) even when strict allowlist / block_private_net ACLs are active.
func (h *EndpointHandle) AllowHostPortForward(containerPort uint16) error {
	if h == nil || containerPort == 0 || h.Policy == nil || h.Policy.Mode == types.NetworkModeNone {
		return nil
	}
	// If no restrictive ACLs exist (plain allow_all without block_private_net/deny rules), no extra ACL is needed.
	if h.Policy.Mode == types.NetworkModeAllowAll && !h.Policy.BlockPrivateNet && len(h.Policy.DenyCIDRs) == 0 && len(h.Policy.DenyPorts) == 0 && len(h.Policy.AllowPorts) == 0 {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.allowedHostPorts == nil {
		h.allowedHostPorts = make(map[uint16]bool)
	}
	if h.allowedHostPorts[containerPort] {
		return nil
	}

	gwCIDR := h.GatewayIP + "/32"
	portStr := strconv.Itoa(int(containerPort))

	if h.isHyperV {
		if h.hvNextInboundWt < 1000 {
			return fmt.Errorf("Hyper-V inbound port-forward ACL weight pool exhausted")
		}
		wt := h.hvNextInboundWt
		h.hvNextInboundWt--
		rule := hvExtACLRule{
			Action:          hvActionAllow,
			Direction:       hvDirInbound,
			Protocol:        "TCP",
			LocalPort:       portStr,
			RemoteIPAddress: gwCIDR,
			RemotePort:      "ANY",
			Weight:          wt,
			Stateful:        true,
		}
		if err := applyHyperVExtendedPortACLs(h.EndpointID, []hvExtACLRule{rule}); err != nil {
			return err
		}
		h.allowedHostPorts[containerPort] = true
		return nil
	}

	if h.endpoint == nil || h.GatewayIP == "" {
		return nil
	}
	policies := buildHostPortForwardACLs(gwCIDR, portStr)
	if err := h.endpoint.ApplyPolicy(hcn.RequestTypeAdd, hcn.PolicyEndpointRequest{
		Policies: policies,
	}); err != nil {
		return err
	}
	h.appliedPolicies = append(h.appliedPolicies, policies...)
	h.allowedHostPorts[containerPort] = true
	return nil
}

// AllowDynamicIPs dynamically appends Allow ACL policies for newly DNS-resolved IPv4 addresses
// on a live running container endpoint (deduplicated per endpoint).
// Process isolation uses HCN v2 WFP ApplyPolicy; Hyper-V isolation uses vSwitch Extended Port ACLs.
func (h *EndpointHandle) AllowDynamicIPs(ips []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.isHyperV {
		var newRules []hvExtACLRule
		for _, ip := range ips {
			cidr := ip + "/32"
			if h.allowedIPs[cidr] {
				continue
			}
			if h.hvNextAllowWt < 200 {
				return fmt.Errorf("Hyper-V dynamic ACL weight pool exhausted")
			}
			newRules = appendHyperVPortAllowRules(newRules, cidr, h.Policy.AllowPorts, &h.hvNextAllowWt)
			h.allowedIPs[cidr] = true
		}
		if len(newRules) == 0 {
			return nil
		}
		return applyHyperVExtendedPortACLs(h.EndpointID, newRules)
	}

	if h.endpoint == nil {
		return fmt.Errorf("endpoint handle has no active HCN endpoint")
	}
	var newPolicies []hcn.EndpointPolicy
	portSpec := joinPorts(h.Policy.AllowPorts)

	for _, ip := range ips {
		cidr := ip + "/32"
		if h.allowedIPs[cidr] {
			continue
		}
		if portSpec != "" {
			newPolicies = appendHostTCPUDP(newPolicies, hcn.ActionTypeAllow, cidr, portSpec, priorityAllow)
		} else {
			newPolicies = append(newPolicies, hostACLOut("", hcn.ActionTypeAllow, cidr, "", priorityAllow))
		}
		h.allowedIPs[cidr] = true
	}

	if len(newPolicies) == 0 {
		return nil
	}
	if err := h.endpoint.ApplyPolicy(hcn.RequestTypeAdd, hcn.PolicyEndpointRequest{
		Policies: newPolicies,
	}); err != nil {
		return err
	}
	h.appliedPolicies = append(h.appliedPolicies, newPolicies...)
	return nil
}

// UpdatePolicy hot-updates the live container's network access policy (DNS rules, kernel ACLs,
// and outbound QoS bandwidth cap) without restarting the container.
// Returns needDNSSwitch=true when the container transitioned from non-DNS-intercepted networking
// to a domain-filtered policy and needs its in-container DNS server pointed at gatewayIP.
func (h *EndpointHandle) UpdatePolicy(newPolicy *types.NetworkPolicy) (needDNSSwitch bool, gatewayIP string, err error) {
	if h == nil {
		return false, "", fmt.Errorf("cannot update network policy: container has no active network interface")
	}
	if newPolicy == nil || newPolicy.Mode == types.NetworkModeNone {
		return false, "", fmt.Errorf("unsupported: cannot hot-switch an active networked container to mode=none; recreate the environment instead")
	}

	newUseDNS := NeedsDNSInterceptor(newPolicy)
	var interceptor *DNSInterceptor
	if newUseDNS {
		if h.GatewayIP == "" {
			return false, "", fmt.Errorf("HCN network has no gateway IPv4 for built-in DNS interceptor")
		}
		if h.interceptor != nil {
			interceptor = h.interceptor
		} else if h.mgr != nil {
			inst, err := h.mgr.ensureDNSInterceptor()
			if err != nil {
				return false, "", err
			}
			interceptor = inst
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	wasUsingDNS := h.useDNS
	restrictive := !(newPolicy.Mode == types.NetworkModeAllowAll && !newPolicy.BlockPrivateNet &&
		len(newPolicy.DenyCIDRs) == 0 && len(newPolicy.DenyPorts) == 0 && len(newPolicy.AllowPorts) == 0)

	if h.isHyperV {
		rules, nextAllowWt := buildInitialHyperVPortACLs(newPolicy, h.GatewayIP, newUseDNS)
		nextInboundWt := hvWeightInboundStart
		if restrictive && h.GatewayIP != "" {
			gwCIDR := h.GatewayIP + "/32"
			for port := range h.allowedHostPorts {
				rules = append(rules, hvExtACLRule{
					Action:          hvActionAllow,
					Direction:       hvDirInbound,
					Protocol:        "TCP",
					LocalPort:       strconv.Itoa(int(port)),
					RemoteIPAddress: gwCIDR,
					RemotePort:      "ANY",
					Weight:          nextInboundWt,
					Stateful:        true,
				})
				nextInboundWt--
			}
		}
		if err := replaceHyperVExtendedPortACLs(h.EndpointID, rules); err != nil {
			return false, "", err
		}
		// Update HCN QOS policy on the underlying endpoint if outbound bandwidth changed.
		if h.endpoint != nil {
			if err := h.updateEndpointQoSLocked(newPolicy.MaxOutboundBandwidthBytes); err != nil {
				return false, "", err
			}
		}
		h.hvNextAllowWt = nextAllowWt
		h.hvNextInboundWt = nextInboundWt
	} else {
		if h.endpoint == nil {
			return false, "", fmt.Errorf("endpoint handle has no active HCN endpoint")
		}
		newPolicies := buildInitialACLPolicies(newPolicy, h.GatewayIP, newUseDNS)
		if qosPol, ok := buildQOSPolicy(newPolicy.MaxOutboundBandwidthBytes); ok {
			newPolicies = append(newPolicies, qosPol)
		}
		if restrictive && h.GatewayIP != "" {
			gwCIDR := h.GatewayIP + "/32"
			for port := range h.allowedHostPorts {
				newPolicies = append(newPolicies, buildHostPortForwardACLs(gwCIDR, strconv.Itoa(int(port)))...)
			}
		}

		if len(h.appliedPolicies) > 0 {
			if err := h.endpoint.ApplyPolicy(hcn.RequestTypeRemove, hcn.PolicyEndpointRequest{
				Policies: h.appliedPolicies,
			}); err != nil {
				return false, "", fmt.Errorf("remove previous HCN endpoint policies: %w", err)
			}
		}
		if len(newPolicies) > 0 {
			if err := h.endpoint.ApplyPolicy(hcn.RequestTypeAdd, hcn.PolicyEndpointRequest{
				Policies: newPolicies,
			}); err != nil {
				// Best-effort rollback so container is not left without ACLs.
				if len(h.appliedPolicies) > 0 {
					_ = h.endpoint.ApplyPolicy(hcn.RequestTypeAdd, hcn.PolicyEndpointRequest{
						Policies: h.appliedPolicies,
					})
				}
				return false, "", fmt.Errorf("apply updated HCN endpoint policies: %w", err)
			}
		}
		h.appliedPolicies = newPolicies
	}

	h.Policy = newPolicy
	h.useDNS = newUseDNS
	if interceptor != nil {
		h.interceptor = interceptor
	}
	h.allowedIPs = make(map[string]bool, len(newPolicy.AllowCIDRs))
	for _, cidr := range newPolicy.AllowCIDRs {
		h.allowedIPs[cidr] = true
	}

	if newUseDNS && h.interceptor != nil && h.EndpointIP != "" {
		h.interceptor.RegisterContainer(h.EndpointIP, newPolicy, h.AllowDynamicIPs)
	} else if !newUseDNS && h.interceptor != nil && h.EndpointIP != "" {
		h.interceptor.UnregisterContainer(h.EndpointIP)
	}

	return !wasUsingDNS && newUseDNS, h.GatewayIP, nil
}

func (h *EndpointHandle) updateEndpointQoSLocked(newBytesPerSec uint64) error {
	var oldQoS []hcn.EndpointPolicy
	var remaining []hcn.EndpointPolicy
	for _, pol := range h.appliedPolicies {
		if pol.Type == hcn.QOS {
			oldQoS = append(oldQoS, pol)
		} else {
			remaining = append(remaining, pol)
		}
	}
	if len(oldQoS) > 0 {
		if err := h.endpoint.ApplyPolicy(hcn.RequestTypeRemove, hcn.PolicyEndpointRequest{
			Policies: oldQoS,
		}); err != nil {
			return fmt.Errorf("remove previous HCN QoS policy: %w", err)
		}
		h.appliedPolicies = remaining
	}
	if pol, ok := buildQOSPolicy(newBytesPerSec); ok {
		if err := h.endpoint.ApplyPolicy(hcn.RequestTypeAdd, hcn.PolicyEndpointRequest{
			Policies: []hcn.EndpointPolicy{pol},
		}); err != nil {
			return fmt.Errorf("apply updated HCN QoS policy: %w", err)
		}
		h.appliedPolicies = append(h.appliedPolicies, pol)
	}
	return nil
}

// EnsureNATNetwork locates the named HCN NAT network (e.g. "nat") or auto-creates it if missing,
// returning its network GUID and host gateway IPv4 address.
func EnsureNATNetwork(networkName string) (networkID, gatewayIP string, err error) {
	if strings.TrimSpace(networkName) == "" {
		networkName = "nat"
	}
	netObj, err := hcn.GetNetworkByName(networkName)
	if err != nil {
		created, cerr := (&hcn.HostComputeNetwork{
			Name:          networkName,
			Type:          hcn.NAT,
			SchemaVersion: hcn.V2SchemaVersion(),
		}).Create()
		if cerr != nil {
			return "", "", fmt.Errorf("HCN network %q not found and auto-create failed: %w (original lookup: %v)", networkName, cerr, err)
		}
		netObj = created
	}

	for _, ipam := range netObj.Ipams {
		for _, sub := range ipam.Subnets {
			for _, r := range sub.Routes {
				if r.NextHop != "" {
					gatewayIP = r.NextHop
					break
				}
			}
			if gatewayIP != "" {
				break
			}
		}
	}
	return netObj.Id, gatewayIP, nil
}

// Manager owns the shared HCN NAT network metadata and lazy built-in DNSInterceptor.
type Manager struct {
	networkName string

	mu          sync.Mutex
	networkID   string
	gatewayIP   string
	interceptor *DNSInterceptor
}

// NewManager creates a network policy manager targeting the given HCN network name (default "nat").
func NewManager(networkName string) *Manager {
	if strings.TrimSpace(networkName) == "" {
		networkName = "nat"
	}
	return &Manager{networkName: networkName}
}

// Close shuts down the built-in DNS interceptor if started.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.interceptor != nil {
		err := m.interceptor.Close()
		m.interceptor = nil
		return err
	}
	return nil
}

func (m *Manager) ensureNetworkLocked() (string, string, error) {
	if m.networkID == "" || m.gatewayIP == "" {
		netID, gwIP, err := EnsureNATNetwork(m.networkName)
		if err != nil {
			return "", "", err
		}
		m.networkID = netID
		m.gatewayIP = gwIP
	}
	return m.networkID, m.gatewayIP, nil
}

func (m *Manager) ensureDNSInterceptorLocked() (*DNSInterceptor, error) {
	if m.gatewayIP == "" {
		return nil, fmt.Errorf("HCN network %q has no gateway IPv4 for built-in DNS interceptor", m.networkName)
	}
	if m.interceptor == nil {
		m.interceptor = NewDNSInterceptor(m.gatewayIP)
	}
	if err := m.interceptor.EnsureStarted(); err != nil {
		return nil, err
	}
	return m.interceptor, nil
}

func (m *Manager) ensureDNSInterceptor() (*DNSInterceptor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, _, err := m.ensureNetworkLocked(); err != nil {
		return nil, err
	}
	return m.ensureDNSInterceptorLocked()
}

// ProvisionEndpoint creates an HCN v2 Endpoint + Namespace enforcing policy (including starting
// the built-in DNS interceptor on <gatewayIP>:53 whenever domain filtering is needed).
func (m *Manager) ProvisionEndpoint(containerID string, policy *types.NetworkPolicy) (*EndpointHandle, error) {
	if policy == nil || policy.Mode == types.NetworkModeNone {
		return nil, nil
	}

	m.mu.Lock()
	netID, gwIP, err := m.ensureNetworkLocked()
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	useDNS := NeedsDNSInterceptor(policy)
	var interceptor *DNSInterceptor
	if useDNS {
		interceptor, err = m.ensureDNSInterceptorLocked()
		if err != nil {
			m.mu.Unlock()
			return nil, err
		}
	}
	m.mu.Unlock()

	policies := buildInitialACLPolicies(policy, gwIP, useDNS)
	if qosPol, ok := buildQOSPolicy(policy.MaxOutboundBandwidthBytes); ok {
		policies = append(policies, qosPol)
	}
	epSpec := &hcn.HostComputeEndpoint{
		Name:               "lockaway-" + containerID,
		HostComputeNetwork: netID,
		Policies:           policies,
		SchemaVersion:      hcn.V2SchemaVersion(),
	}
	if useDNS {
		epSpec.Dns = hcn.Dns{
			ServerList: []string{gwIP},
		}
	}

	createdEP, err := epSpec.Create()
	if err != nil {
		return nil, fmt.Errorf("create HCN v2 endpoint (%s): %w", containerID, err)
	}

	ns, err := hcn.NewNamespace(hcn.NamespaceTypeHost).Create()
	if err != nil {
		_ = createdEP.Delete()
		return nil, fmt.Errorf("create HCN namespace: %w", err)
	}
	if err := hcn.AddNamespaceEndpoint(ns.Id, createdEP.Id); err != nil {
		_ = ns.Delete()
		_ = createdEP.Delete()
		return nil, fmt.Errorf("attach endpoint to HCN namespace: %w", err)
	}

	var epIP string
	for _, cfg := range createdEP.IpConfigurations {
		if cfg.IpAddress != "" {
			epIP = cfg.IpAddress
			break
		}
	}

	handle := &EndpointHandle{
		EndpointID:      createdEP.Id,
		NamespaceID:     ns.Id,
		EndpointIP:      epIP,
		GatewayIP:       gwIP,
		Policy:          policy,
		endpoint:        createdEP,
		mgr:             m,
		interceptor:     interceptor,
		useDNS:          useDNS,
		allowedIPs:      make(map[string]bool),
		appliedPolicies: append([]hcn.EndpointPolicy(nil), policies...),
	}
	for _, cidr := range policy.AllowCIDRs {
		handle.allowedIPs[cidr] = true
	}

	if useDNS && interceptor != nil && epIP != "" {
		interceptor.RegisterContainer(epIP, policy, handle.AllowDynamicIPs)
	}

	return handle, nil
}

func buildHostPortForwardACLs(gwCIDR, portStr string) []hcn.EndpointPolicy {
	return []hcn.EndpointPolicy{
		mustACLPolicy(hcn.AclPolicySetting{
			Protocols:       "6",
			Action:          hcn.ActionTypeAllow,
			Direction:       hcn.DirectionTypeIn,
			LocalPorts:      portStr,
			RemoteAddresses: gwCIDR,
			RuleType:        hcn.RuleTypeHost,
			Priority:        priorityHostFwd,
		}),
		mustACLPolicy(hcn.AclPolicySetting{
			Protocols:       "6",
			Action:          hcn.ActionTypeAllow,
			Direction:       hcn.DirectionTypeOut,
			LocalPorts:      portStr,
			RemoteAddresses: gwCIDR,
			RuleType:        hcn.RuleTypeHost,
			Priority:        priorityHostFwd,
		}),
	}
}

func buildQOSPolicy(bytesPerSec uint64) (hcn.EndpointPolicy, bool) {
	if bytesPerSec == 0 {
		return hcn.EndpointPolicy{}, false
	}
	rawQos, err := json.Marshal(hcn.QosPolicySetting{
		MaximumOutgoingBandwidthInBytes: bytesPerSec,
	})
	if err != nil {
		return hcn.EndpointPolicy{}, false
	}
	return hcn.EndpointPolicy{
		Type:     hcn.QOS,
		Settings: rawQos,
	}, true
}

func hostACLOut(proto string, action hcn.ActionType, remoteAddr, remotePorts string, prio uint16) hcn.EndpointPolicy {
	return mustACLPolicy(hcn.AclPolicySetting{
		Protocols:       proto,
		Action:          action,
		Direction:       hcn.DirectionTypeOut,
		RemoteAddresses: remoteAddr,
		RemotePorts:     remotePorts,
		RuleType:        hcn.RuleTypeHost,
		Priority:        prio,
	})
}

func appendHostTCPUDP(policies []hcn.EndpointPolicy, action hcn.ActionType, remoteAddr, remotePorts string, prio uint16) []hcn.EndpointPolicy {
	return append(policies,
		hostACLOut("6", action, remoteAddr, remotePorts, prio),
		hostACLOut("17", action, remoteAddr, remotePorts, prio),
	)
}

func buildInitialACLPolicies(p *types.NetworkPolicy, gwIP string, useDNS bool) []hcn.EndpointPolicy {
	var policies []hcn.EndpointPolicy

	// 1. Priority 150-160: Lock DNS to LockAway's built-in interceptor on gwIP:53 and block external DNS / DoT.
	if useDNS && gwIP != "" {
		policies = appendHostTCPUDP(policies, hcn.ActionTypeAllow, gwIP+"/32", "53", priorityDNSAllow)
		policies = appendHostTCPUDP(policies, hcn.ActionTypeBlock, "0.0.0.0/0", "53", priorityDNSBlock)
		policies = append(policies, hostACLOut("6", hcn.ActionTypeBlock, "0.0.0.0/0", "853", priorityDNSBlock))
	}

	// 2. Priority 200: Explicit Deny rules (DenyCIDRs, DenyPorts, BlockPrivateNet).
	var denyCIDRs []string
	denyCIDRs = append(denyCIDRs, p.DenyCIDRs...)
	if p.BlockPrivateNet {
		denyCIDRs = append(denyCIDRs, PrivateCIDRs...)
	}
	if len(denyCIDRs) > 0 {
		policies = append(policies, hostACLOut("", hcn.ActionTypeBlock, strings.Join(denyCIDRs, ","), "", priorityDeny))
	}
	if denyPorts := joinPorts(p.DenyPorts); denyPorts != "" {
		policies = appendHostTCPUDP(policies, hcn.ActionTypeBlock, "0.0.0.0/0", denyPorts, priorityDeny)
	}

	// 3. Priority 300: Explicit Allow rules (AllowCIDRs; in allowlist mode, DNS-resolved IPs are
	// also dynamically added at this priority).
	allowPorts := joinPorts(p.AllowPorts)
	if len(p.AllowCIDRs) > 0 {
		addrList := strings.Join(p.AllowCIDRs, ",")
		if allowPorts != "" {
			policies = appendHostTCPUDP(policies, hcn.ActionTypeAllow, addrList, allowPorts, priorityAllow)
		} else {
			policies = append(policies, hostACLOut("", hcn.ActionTypeAllow, addrList, "", priorityAllow))
		}
	} else if p.Mode != types.NetworkModeAllowlist && allowPorts != "" {
		// If allow_ports is set in denylist/allow_all mode, allow only those ports and block the rest.
		policies = appendHostTCPUDP(policies, hcn.ActionTypeAllow, "0.0.0.0/0", allowPorts, priorityAllow)
	}

	// 4. Priority 500: Default catch-all outbound rule.
	if p.Mode == types.NetworkModeAllowlist || (p.Mode != types.NetworkModeAllowlist && allowPorts != "") {
		policies = append(policies, hostACLOut("", hcn.ActionTypeBlock, "0.0.0.0/0", "", priorityDefaultAct))
	} else if len(policies) > 0 {
		policies = append(policies, hostACLOut("", hcn.ActionTypeAllow, "0.0.0.0/0", "", priorityDefaultAct))
	}

	return policies
}

func joinPorts(ports []uint16) string {
	if len(ports) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		if p > 0 {
			parts = append(parts, strconv.Itoa(int(p)))
		}
	}
	return strings.Join(parts, ",")
}

func mustACLPolicy(acl hcn.AclPolicySetting) hcn.EndpointPolicy {
	raw, err := json.Marshal(acl)
	if err != nil {
		panic(fmt.Sprintf("marshal HCN ACL policy: %v", err))
	}
	return hcn.EndpointPolicy{
		Type:     hcn.ACL,
		Settings: raw,
	}
}
