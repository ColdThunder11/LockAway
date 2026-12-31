package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// ResourceLimitsConfig groups HCS v2 & HCN resource limits in server or container YAML files.
type ResourceLimitsConfig struct {
	MemoryMB            int64  `yaml:"memory_mb,omitempty" json:"memory_mb,omitempty"`
	CPUCount            uint32 `yaml:"cpu_count,omitempty" json:"cpu_count,omitempty"`
	CPUMaximum          int32  `yaml:"cpu_maximum,omitempty" json:"cpu_maximum,omitempty"`
	CPUWeight           int32  `yaml:"cpu_weight,omitempty" json:"cpu_weight,omitempty"`
	ScratchSizeGB       uint64 `yaml:"scratch_size_gb,omitempty" json:"scratch_size_gb,omitempty"`
	StorageIOPSMax      int32  `yaml:"storage_iops_max,omitempty" json:"storage_iops_max,omitempty"`
	StorageBandwidthMax int32  `yaml:"storage_bandwidth_max,omitempty" json:"storage_bandwidth_max,omitempty"`
	NetworkBandwidthMax uint64 `yaml:"network_bandwidth_max,omitempty" json:"network_bandwidth_max,omitempty"`
}

// LogRotationConfig configures size-based rotation for service.log.
type LogRotationConfig struct {
	MaxSizeMB  int  `yaml:"max_size_mb,omitempty" json:"max_size_mb,omitempty"`
	MaxBackups *int `yaml:"max_backups,omitempty" json:"max_backups,omitempty"`
}

// NetworkPolicyYAML mirrors types.NetworkPolicy with explicit yaml struct tags so KnownFields(true)
// validates every field cleanly.
type NetworkPolicyYAML struct {
	Mode                      types.NetworkMode `yaml:"mode,omitempty" json:"mode,omitempty"`
	AllowDomains              []string          `yaml:"allow_domains,omitempty" json:"allow_domains,omitempty"`
	DenyDomains               []string          `yaml:"deny_domains,omitempty" json:"deny_domains,omitempty"`
	AllowCIDRs                []string          `yaml:"allow_cidrs,omitempty" json:"allow_cidrs,omitempty"`
	DenyCIDRs                 []string          `yaml:"deny_cidrs,omitempty" json:"deny_cidrs,omitempty"`
	AllowPorts                []uint16          `yaml:"allow_ports,omitempty" json:"allow_ports,omitempty"`
	DenyPorts                 []uint16          `yaml:"deny_ports,omitempty" json:"deny_ports,omitempty"`
	BlockPrivateNet           bool              `yaml:"block_private_net,omitempty" json:"block_private_net,omitempty"`
	UpstreamDNS               []string          `yaml:"upstream_dns,omitempty" json:"upstream_dns,omitempty"`
	MaxOutboundBandwidthBytes uint64            `yaml:"max_outbound_bandwidth_bytes,omitempty" json:"max_outbound_bandwidth_bytes,omitempty"`
}

func (n *NetworkPolicyYAML) ToTypes() *types.NetworkPolicy {
	if n == nil {
		return nil
	}
	return &types.NetworkPolicy{
		Mode:                      n.Mode,
		AllowDomains:              append([]string(nil), n.AllowDomains...),
		DenyDomains:               append([]string(nil), n.DenyDomains...),
		AllowCIDRs:                append([]string(nil), n.AllowCIDRs...),
		DenyCIDRs:                 append([]string(nil), n.DenyCIDRs...),
		AllowPorts:                append([]uint16(nil), n.AllowPorts...),
		DenyPorts:                 append([]uint16(nil), n.DenyPorts...),
		BlockPrivateNet:           n.BlockPrivateNet,
		UpstreamDNS:               append([]string(nil), n.UpstreamDNS...),
		MaxOutboundBandwidthBytes: n.MaxOutboundBandwidthBytes,
	}
}

// MountSpecYAML mirrors types.MountSpec with explicit yaml struct tags.
type MountSpecYAML struct {
	HostPath      string `yaml:"host_path" json:"host_path"`
	ContainerPath string `yaml:"container_path" json:"container_path"`
	ReadOnly      bool   `yaml:"read_only,omitempty" json:"read_only,omitempty"`
}

// PortForwardYAML mirrors types.PortForwardRequest with explicit yaml struct tags.
type PortForwardYAML struct {
	ContainerPort uint16 `yaml:"container_port" json:"container_port"`
	HostPort      uint16 `yaml:"host_port,omitempty" json:"host_port,omitempty"`
	HostIP        string `yaml:"host_ip,omitempty" json:"host_ip,omitempty"`
	Protocol      string `yaml:"protocol,omitempty" json:"protocol,omitempty"`
}

// BackgroundProcessYAML mirrors types.StartProcessRequest for auto-starting daemons in container YAML.
type BackgroundProcessYAML struct {
	Name           string            `yaml:"name,omitempty" json:"name,omitempty"`
	Command        string            `yaml:"command" json:"command"`
	Shell          types.ShellType   `yaml:"shell,omitempty" json:"shell,omitempty"`
	WorkDir        string            `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Env            map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Stdin          string            `yaml:"stdin,omitempty" json:"stdin,omitempty"`
	User           string            `yaml:"user,omitempty" json:"user,omitempty"`
	TimeoutSeconds int               `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	Interactive    bool              `yaml:"interactive,omitempty" json:"interactive,omitempty"`
	TTY            bool              `yaml:"tty,omitempty" json:"tty,omitempty"`
}

// ServerConfig represents a YAML/JSON daemon configuration file passed via `--config lockaway.yaml`
// to `lockaway serve`, `lockaway service install`, or `lockaway mcp`.
type ServerConfig struct {
	ServiceName       string               `yaml:"service_name,omitempty" json:"service_name,omitempty"`
	Addr              string               `yaml:"addr,omitempty" json:"addr,omitempty"`
	Pipe              string               `yaml:"pipe,omitempty" json:"pipe,omitempty"`
	PipeUsers         []string             `yaml:"pipe_users,omitempty" json:"pipe_users,omitempty"`
	PipeSDDL          string               `yaml:"pipe_sddl,omitempty" json:"pipe_sddl,omitempty"`
	Token             string               `yaml:"token,omitempty" json:"token,omitempty"`
	DataDir           string               `yaml:"data_dir,omitempty" json:"data_dir,omitempty"`
	Image             string               `yaml:"image,omitempty" json:"image,omitempty"`
	Isolation         string               `yaml:"isolation,omitempty" json:"isolation,omitempty"`
	DefaultShell      string               `yaml:"default_shell,omitempty" json:"default_shell,omitempty"`
	Network           string               `yaml:"network,omitempty" json:"network,omitempty"`
	TTL               string               `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	ExecTimeout       string               `yaml:"exec_timeout,omitempty" json:"exec_timeout,omitempty"`
	MaxEnvs           *int                 `yaml:"max_envs,omitempty" json:"max_envs,omitempty"`
	WarmPool          *int                 `yaml:"warm_pool,omitempty" json:"warm_pool,omitempty"`
	AsyncDestroy      *bool                `yaml:"async_destroy,omitempty" json:"async_destroy,omitempty"`
	ReuseShell        *bool                `yaml:"reuse_shell,omitempty" json:"reuse_shell,omitempty"`
	GPU               *bool                `yaml:"gpu,omitempty" json:"gpu,omitempty"`
	MCP               *bool                `yaml:"mcp,omitempty" json:"mcp,omitempty"`
	CleanupOrphans    *bool                `yaml:"cleanup_orphans,omitempty" json:"cleanup_orphans,omitempty"`
	AllowedHostRoots  []string             `yaml:"allowed_host_roots,omitempty" json:"allowed_host_roots,omitempty"`
	DisableHostMounts *bool                `yaml:"disable_host_mounts,omitempty" json:"disable_host_mounts,omitempty"`
	Log               LogRotationConfig    `yaml:"log,omitempty" json:"log,omitempty"`
	Resources         ResourceLimitsConfig `yaml:"resources,omitempty" json:"resources,omitempty"`
	NetworkPolicy     *NetworkPolicyYAML   `yaml:"network_policy,omitempty" json:"network_policy,omitempty"`
}

// ParseTTL parses ServerConfig.TTL if non-empty.
func (s *ServerConfig) ParseTTL(fallback time.Duration) (time.Duration, error) {
	if s == nil {
		return fallback, nil
	}
	return parseConfigDuration(s.TTL, "ttl", fallback)
}

// ParseExecTimeout parses ServerConfig.ExecTimeout if non-empty.
func (s *ServerConfig) ParseExecTimeout(fallback time.Duration) (time.Duration, error) {
	if s == nil {
		return fallback, nil
	}
	return parseConfigDuration(s.ExecTimeout, "exec_timeout", fallback)
}

func parseConfigDuration(raw, field string, fallback time.Duration) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q in config: %w", field, raw, err)
	}
	return d, nil
}

func cloneEnvMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ContainerConfig represents a declarative YAML/JSON container environment specification
// passed via `-f sandbox.yaml` to `lockaway create -f` or `lockaway run -f`.
type ContainerConfig struct {
	Name                string                  `yaml:"name,omitempty" json:"name,omitempty"`
	Image               string                  `yaml:"image,omitempty" json:"image,omitempty"`
	Isolation           types.IsolationMode     `yaml:"isolation,omitempty" json:"isolation,omitempty"`
	Lifecycle           types.LifecycleMode     `yaml:"lifecycle,omitempty" json:"lifecycle,omitempty"`
	TTLSeconds          int                     `yaml:"ttl_seconds,omitempty" json:"ttl_seconds,omitempty"`
	Hostname            string                  `yaml:"hostname,omitempty" json:"hostname,omitempty"`
	WorkDir             string                  `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Shell               types.ShellType         `yaml:"shell,omitempty" json:"shell,omitempty"`
	Command             string                  `yaml:"command,omitempty" json:"command,omitempty"`
	Stdin               string                  `yaml:"stdin,omitempty" json:"stdin,omitempty"`
	User                string                  `yaml:"user,omitempty" json:"user,omitempty"`
	TimeoutSeconds      int                     `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
	Env                 map[string]string       `yaml:"env,omitempty" json:"env,omitempty"`
	Mounts              []MountSpecYAML         `yaml:"mounts,omitempty" json:"mounts,omitempty"`
	Resources           ResourceLimitsConfig    `yaml:"resources,omitempty" json:"resources,omitempty"`
	MemoryMB            int64                   `yaml:"memory_mb,omitempty" json:"memory_mb,omitempty"`
	CPUCount            uint32                  `yaml:"cpu_count,omitempty" json:"cpu_count,omitempty"`
	CPUMaximum          int32                   `yaml:"cpu_maximum,omitempty" json:"cpu_maximum,omitempty"`
	CPUWeight           int32                   `yaml:"cpu_weight,omitempty" json:"cpu_weight,omitempty"`
	ScratchSizeGB       uint64                  `yaml:"scratch_size_gb,omitempty" json:"scratch_size_gb,omitempty"`
	StorageIOPSMax      int32                   `yaml:"storage_iops_max,omitempty" json:"storage_iops_max,omitempty"`
	StorageBandwidthMax int32                   `yaml:"storage_bandwidth_max,omitempty" json:"storage_bandwidth_max,omitempty"`
	NetworkBandwidthMax uint64                  `yaml:"network_bandwidth_max,omitempty" json:"network_bandwidth_max,omitempty"`
	EnableNetwork       bool                    `yaml:"enable_network,omitempty" json:"enable_network,omitempty"`
	NetworkPolicy       *NetworkPolicyYAML      `yaml:"network_policy,omitempty" json:"network_policy,omitempty"`
	EnableGPU           bool                    `yaml:"enable_gpu,omitempty" json:"enable_gpu,omitempty"`
	GPUDeviceIDs        []string                `yaml:"gpu_device_ids,omitempty" json:"gpu_device_ids,omitempty"`
	Ports               []PortForwardYAML       `yaml:"ports,omitempty" json:"ports,omitempty"`
	Processes           []BackgroundProcessYAML `yaml:"processes,omitempty" json:"processes,omitempty"`
}

func (c *ContainerConfig) effectiveResources() ResourceLimitsConfig {
	r := c.Resources
	if c.MemoryMB != 0 {
		r.MemoryMB = c.MemoryMB
	}
	if c.CPUCount != 0 {
		r.CPUCount = c.CPUCount
	}
	if c.CPUMaximum != 0 {
		r.CPUMaximum = c.CPUMaximum
	}
	if c.CPUWeight != 0 {
		r.CPUWeight = c.CPUWeight
	}
	if c.ScratchSizeGB != 0 {
		r.ScratchSizeGB = c.ScratchSizeGB
	}
	if c.StorageIOPSMax != 0 {
		r.StorageIOPSMax = c.StorageIOPSMax
	}
	if c.StorageBandwidthMax != 0 {
		r.StorageBandwidthMax = c.StorageBandwidthMax
	}
	if c.NetworkBandwidthMax != 0 {
		r.NetworkBandwidthMax = c.NetworkBandwidthMax
	}
	return r
}

func (c *ContainerConfig) typesMounts() []types.MountSpec {
	if len(c.Mounts) == 0 {
		return nil
	}
	out := make([]types.MountSpec, 0, len(c.Mounts))
	for _, m := range c.Mounts {
		out = append(out, types.MountSpec{
			HostPath:      m.HostPath,
			ContainerPath: m.ContainerPath,
			ReadOnly:      m.ReadOnly,
		})
	}
	return out
}

// ToCreateEnvRequest converts the YAML container spec into a CreateEnvRequest.
func (c *ContainerConfig) ToCreateEnvRequest() types.CreateEnvRequest {
	res := c.effectiveResources()
	return types.CreateEnvRequest{
		Name:                c.Name,
		Image:               c.Image,
		Isolation:           c.Isolation,
		Lifecycle:           c.Lifecycle,
		TTLSeconds:          c.TTLSeconds,
		MemoryMB:            res.MemoryMB,
		CPUCount:            res.CPUCount,
		CPUMaximum:          res.CPUMaximum,
		CPUWeight:           res.CPUWeight,
		Hostname:            c.Hostname,
		WorkDir:             c.WorkDir,
		Env:                 cloneEnvMap(c.Env),
		Mounts:              c.typesMounts(),
		ScratchSizeGB:       res.ScratchSizeGB,
		StorageIOPSMax:      res.StorageIOPSMax,
		StorageBandwidthMax: res.StorageBandwidthMax,
		NetworkBandwidthMax: res.NetworkBandwidthMax,
		EnableNetwork:       c.EnableNetwork,
		NetworkPolicy:       c.NetworkPolicy.ToTypes(),
		EnableGPU:           c.EnableGPU,
		GPUDeviceIDs:        append([]string(nil), c.GPUDeviceIDs...),
	}
}

// ToRunEphemeralRequest converts the YAML container spec into a RunEphemeralRequest.
func (c *ContainerConfig) ToRunEphemeralRequest(overrideCmd string, overrideShell types.ShellType) types.RunEphemeralRequest {
	res := c.effectiveResources()
	cmd := strings.TrimSpace(overrideCmd)
	if cmd == "" {
		cmd = strings.TrimSpace(c.Command)
	}
	sh := overrideShell
	if sh == "" {
		sh = c.Shell
	}
	return types.RunEphemeralRequest{
		Image:               c.Image,
		Isolation:           c.Isolation,
		Command:             cmd,
		Shell:               sh,
		WorkDir:             c.WorkDir,
		Env:                 cloneEnvMap(c.Env),
		Stdin:               c.Stdin,
		TimeoutSeconds:      c.TimeoutSeconds,
		MemoryMB:            res.MemoryMB,
		CPUCount:            res.CPUCount,
		CPUMaximum:          res.CPUMaximum,
		CPUWeight:           res.CPUWeight,
		ScratchSizeGB:       res.ScratchSizeGB,
		StorageIOPSMax:      res.StorageIOPSMax,
		StorageBandwidthMax: res.StorageBandwidthMax,
		NetworkBandwidthMax: res.NetworkBandwidthMax,
		Mounts:              c.typesMounts(),
		User:                c.User,
		EnableNetwork:       c.EnableNetwork,
		NetworkPolicy:       c.NetworkPolicy.ToTypes(),
		EnableGPU:           c.EnableGPU,
		GPUDeviceIDs:        append([]string(nil), c.GPUDeviceIDs...),
	}
}

// LoadServerConfig loads and strictly validates a YAML or JSON ServerConfig file.
func LoadServerConfig(path string) (*ServerConfig, error) {
	var cfg ServerConfig
	if err := decodeYAMLOrJSONFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("load server config %q: %w", path, err)
	}
	return &cfg, nil
}

// LoadContainerConfig loads and strictly validates a YAML or JSON ContainerConfig file.
func LoadContainerConfig(path string) (*ContainerConfig, error) {
	var cfg ContainerConfig
	if err := decodeYAMLOrJSONFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("load container config %q: %w", path, err)
	}
	return &cfg, nil
}

func decodeYAMLOrJSONFile(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if strings.EqualFold(filepath.Ext(path), ".json") {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		return dec.Decode(dst)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	return dec.Decode(dst)
}
