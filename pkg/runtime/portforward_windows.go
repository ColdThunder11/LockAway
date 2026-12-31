//go:build windows

package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coldthunder11/lockaway/pkg/types"
)

type portForwardEntry struct {
	info     types.PortForwardInfo
	listener net.Listener

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

func (pf *portForwardEntry) close() {
	pf.mu.Lock()
	if pf.closed {
		pf.mu.Unlock()
		return
	}
	pf.closed = true
	ln := pf.listener
	conns := make([]net.Conn, 0, len(pf.conns))
	for c := range pf.conns {
		conns = append(conns, c)
	}
	pf.conns = nil
	pf.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

func (pf *portForwardEntry) trackConn(c net.Conn) bool {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	if pf.closed {
		return false
	}
	if pf.conns == nil {
		pf.conns = make(map[net.Conn]struct{})
	}
	pf.conns[c] = struct{}{}
	return true
}

func (pf *portForwardEntry) untrackConn(c net.Conn) {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	delete(pf.conns, c)
}

func (pf *portForwardEntry) serve() {
	targetAddr := net.JoinHostPort(pf.info.ContainerIP, strconv.Itoa(int(pf.info.ContainerPort)))
	for {
		clientConn, err := pf.listener.Accept()
		if err != nil {
			return
		}
		if !pf.trackConn(clientConn) {
			_ = clientConn.Close()
			continue
		}
		go func(src net.Conn) {
			defer func() {
				pf.untrackConn(src)
				_ = src.Close()
			}()

			dst, err := net.DialTimeout("tcp4", targetAddr, 5*time.Second)
			if err != nil {
				return
			}
			if !pf.trackConn(dst) {
				_ = dst.Close()
				return
			}
			defer func() {
				pf.untrackConn(dst)
				_ = dst.Close()
			}()

			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = io.Copy(dst, src)
				if tc, ok := dst.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}()
			go func() {
				defer wg.Done()
				_, _ = io.Copy(src, dst)
				if tc, ok := src.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
			}()
			wg.Wait()
		}(clientConn)
	}
}

// ContainerIP returns the container's NAT IPv4 address if networking is enabled, or "".
func (c *hcsContainer) ContainerIP() string {
	if c.netHandle == nil {
		return ""
	}
	return c.netHandle.EndpointIP
}

// ForwardPort binds a host TCP listener (default 127.0.0.1:<ephemeral>) and forwards connections
// to containerIP:containerPort in both Process and Hyper-V isolation modes.
func (c *hcsContainer) ForwardPort(ctx context.Context, req types.PortForwardRequest) (*types.PortForwardInfo, error) {
	if req.ContainerPort == 0 {
		return nil, fmt.Errorf("container_port must be between 1 and 65535")
	}
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" {
		return nil, fmt.Errorf("unsupported port forward protocol %q (only 'tcp' is supported)", proto)
	}

	hostIP := strings.TrimSpace(req.HostIP)
	if hostIP == "" {
		hostIP = "127.0.0.1"
	}
	if parsed := net.ParseIP(hostIP); parsed == nil || parsed.To4() == nil {
		return nil, fmt.Errorf("invalid host_ip %q (must be an IPv4 address such as 127.0.0.1 or 0.0.0.0)", hostIP)
	}

	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	nh := c.netHandle
	c.mu.Unlock()

	if nh == nil || nh.EndpointIP == "" {
		return nil, fmt.Errorf("port forwarding requires container networking (create environment with enable_network=true or network_policy.mode=allow_all|denylist|allowlist)")
	}

	// Ensure host gateway -> containerPort TCP traffic is permitted even under strict allowlist / block_private_net ACLs.
	if err := nh.AllowHostPortForward(req.ContainerPort); err != nil {
		return nil, fmt.Errorf("open ACL for port forward %d: %w", req.ContainerPort, err)
	}

	listenSpec := net.JoinHostPort(hostIP, strconv.Itoa(int(req.HostPort)))
	ln, err := net.Listen("tcp4", listenSpec)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", listenSpec, err)
	}

	actualPort := uint16(ln.Addr().(*net.TCPAddr).Port)
	info := types.PortForwardInfo{
		ID:            "pf-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		EnvID:         c.id,
		HostIP:        hostIP,
		HostPort:      actualPort,
		ContainerIP:   nh.EndpointIP,
		ContainerPort: req.ContainerPort,
		Protocol:      proto,
		ListenAddr:    net.JoinHostPort(hostIP, strconv.Itoa(int(actualPort))),
		CreatedAt:     time.Now().UTC(),
	}

	entry := &portForwardEntry{
		info:     info,
		listener: ln,
		conns:    make(map[net.Conn]struct{}),
	}

	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		entry.close()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	if c.portForwards == nil {
		c.portForwards = make(map[string]*portForwardEntry)
	}
	c.portForwards[info.ID] = entry
	c.mu.Unlock()

	go entry.serve()
	return &info, nil
}

// ListPortForwards returns all active port forwards for this container ordered by creation time.
func (c *hcsContainer) ListPortForwards() []types.PortForwardInfo {
	c.mu.Lock()
	out := make([]types.PortForwardInfo, 0, len(c.portForwards))
	for _, pf := range c.portForwards {
		out = append(out, pf.info)
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// UnforwardPort closes and removes a port forward matched by forward ID (e.g. "pf-...")
// or by container port number (e.g. "8000").
func (c *hcsContainer) UnforwardPort(_ context.Context, idOrContainerPort string) error {
	key := strings.TrimSpace(idOrContainerPort)
	if key == "" {
		return fmt.Errorf("port forward id cannot be empty")
	}

	c.mu.Lock()
	var targets []*portForwardEntry
	if pf, ok := c.portForwards[key]; ok {
		targets = append(targets, pf)
		delete(c.portForwards, key)
	} else if portNum, err := strconv.Atoi(key); err == nil && portNum > 0 && portNum <= 65535 {
		for id, pf := range c.portForwards {
			if int(pf.info.ContainerPort) == portNum {
				targets = append(targets, pf)
				delete(c.portForwards, id)
			}
		}
	}
	c.mu.Unlock()

	if len(targets) == 0 {
		return fmt.Errorf("port forward not found: %s", key)
	}
	for _, pf := range targets {
		pf.close()
	}
	return nil
}

func (c *hcsContainer) closeAllPortForwardsLocked() []*portForwardEntry {
	entries := make([]*portForwardEntry, 0, len(c.portForwards))
	for _, pf := range c.portForwards {
		entries = append(entries, pf)
	}
	c.portForwards = nil
	return entries
}
