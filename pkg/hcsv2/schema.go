package hcsv2

import "time"

// GPUClassGUID is the Windows device interface class GUID for display adapters
// (GUID_DISPLAY_DEVICE_ARRIVAL), used with AssignedDevices to map host GPUs
// into Windows containers for DirectX / DirectML / WDDM CUDA workloads.
const GPUClassGUID = "5B45201D-F2F2-4F3B-85BB-30FF1F953599"

// Version identifies the HCS JSON schema version.
type Version struct {
	Major int32 `json:"Major,omitempty"`
	Minor int32 `json:"Minor,omitempty"`
}

// SchemaV21 returns HCS Schema Version 2.1.
func SchemaV21() *Version {
	return &Version{Major: 2, Minor: 1}
}

// ComputeSystem is the top-level HCS v2 compute system creation document.
type ComputeSystem struct {
	Owner                             string          `json:"Owner,omitempty"`
	SchemaVersion                     *Version        `json:"SchemaVersion,omitempty"`
	HostingSystemId                   string          `json:"HostingSystemId,omitempty"`
	HostedSystem                      any             `json:"HostedSystem,omitempty"`
	Container                         *Container      `json:"Container,omitempty"`
	VirtualMachine                    *VirtualMachine `json:"VirtualMachine,omitempty"`
	ShouldTerminateOnLastHandleClosed bool            `json:"ShouldTerminateOnLastHandleClosed,omitempty"`
}

// Container configures a Windows container (Process-isolated or UVM-hosted).
type Container struct {
	GuestOs           *GuestOs          `json:"GuestOs,omitempty"`
	Storage           *Storage          `json:"Storage,omitempty"`
	MappedDirectories []MappedDirectory `json:"MappedDirectories,omitempty"`
	MappedPipes       []MappedPipe      `json:"MappedPipes,omitempty"`
	Memory            *Memory           `json:"Memory,omitempty"`
	Processor         *Processor        `json:"Processor,omitempty"`
	Networking        *Networking       `json:"Networking,omitempty"`
	AssignedDevices   []Device          `json:"AssignedDevices,omitempty"`
}

// GuestOs holds basic OS properties for a container.
type GuestOs struct {
	HostName string `json:"HostName,omitempty"`
}

// StorageQoS sets disk IOPS and throughput caps in HCS v2 (Schema 2.1).
type StorageQoS struct {
	IopsMaximum      int32 `json:"IopsMaximum,omitempty"`
	BandwidthMaximum int32 `json:"BandwidthMaximum,omitempty"`
}

// Storage describes the read-only layer stack and writable scratch volume of a container.
type Storage struct {
	Layers []Layer `json:"Layers,omitempty"`
	// Path must be a volume GUID path with a trailing backslash (e.g. \\?\Volume{GUID}\) for HCS v2 Process containers.
	Path string      `json:"Path,omitempty"`
	QoS  *StorageQoS `json:"QoS,omitempty"`
}

// Layer describes one read-only image layer (wcifs directory or mounted CimFS volume).
type Layer struct {
	Id       string `json:"Id,omitempty"`
	Path     string `json:"Path,omitempty"`
	PathType string `json:"PathType,omitempty"`
}

// MappedDirectory binds a host directory (or UVM path) into a container path.
type MappedDirectory struct {
	HostPath      string `json:"HostPath,omitempty"`
	HostPathType  string `json:"HostPathType,omitempty"`
	ContainerPath string `json:"ContainerPath,omitempty"`
	ReadOnly      bool   `json:"ReadOnly,omitempty"`
}

// MappedPipe binds a host named pipe into a container.
type MappedPipe struct {
	HostPath          string `json:"HostPath,omitempty"`
	ContainerPipeName string `json:"ContainerPipeName,omitempty"`
}

// Memory sets container memory limits in MiB.
type Memory struct {
	SizeInMB uint64 `json:"SizeInMB,omitempty"`
}

// Processor sets container CPU limits.
type Processor struct {
	Count   int32 `json:"Count,omitempty"`
	Maximum int32 `json:"Maximum,omitempty"`
	Weight  int32 `json:"Weight,omitempty"`
}

// Networking binds the container to an HCN network namespace / adapters.
type Networking struct {
	AllowUnqualifiedDnsQuery bool     `json:"AllowUnqualifiedDnsQuery,omitempty"`
	Namespace                string   `json:"Namespace,omitempty"`
	NetworkAdapters          []string `json:"NetworkAdapters,omitempty"`
}

// DeviceType selects how a host device is matched for AssignedDevices.
type DeviceType string

const (
	DeviceClassGUID  DeviceType = "ClassGuid"
	DeviceInstanceID DeviceType = "DeviceInstance"
)

// Device maps a host hardware device class or instance (e.g. GPU) into a container.
type Device struct {
	Type               DeviceType `json:"Type,omitempty"`
	InterfaceClassGuid string     `json:"InterfaceClassGuid,omitempty"`
	LocationPath       string     `json:"LocationPath,omitempty"`
}

// ProcessParameters configures a process started via HcsCreateProcess.
type ProcessParameters struct {
	ApplicationName  string            `json:"ApplicationName,omitempty"`
	CommandLine      string            `json:"CommandLine,omitempty"`
	User             string            `json:"User,omitempty"`
	WorkingDirectory string            `json:"WorkingDirectory,omitempty"`
	Environment      map[string]string `json:"Environment,omitempty"`
	RestrictedToken  bool              `json:"RestrictedToken,omitempty"`
	EmulateConsole   bool              `json:"EmulateConsole,omitempty"`
	CreateStdInPipe  bool              `json:"CreateStdInPipe,omitempty"`
	CreateStdOutPipe bool              `json:"CreateStdOutPipe,omitempty"`
	CreateStdErrPipe bool              `json:"CreateStdErrPipe,omitempty"`
	// ConsoleSize is [height, width] when EmulateConsole is true.
	ConsoleSize []int32 `json:"ConsoleSize,omitempty"`
}

// ProcessStatus is returned by HcsGetProcessProperties.
type ProcessStatus struct {
	ProcessId      uint32 `json:"ProcessId,omitempty"`
	Exited         bool   `json:"Exited,omitempty"`
	ExitCode       uint32 `json:"ExitCode,omitempty"`
	LastWaitResult int32  `json:"LastWaitResult,omitempty"`
}

// ProcessModifyRequest is sent via HcsModifyProcess (e.g. CloseHandle or ConsoleSize).
type ProcessModifyRequest struct {
	Operation   string              `json:"Operation,omitempty"`
	ConsoleSize *ProcessConsoleSize `json:"ConsoleSize,omitempty"`
	CloseHandle *ProcessCloseHandle `json:"CloseHandle,omitempty"`
}

// ProcessConsoleSize sets the console window dimensions via HcsModifyProcess.
type ProcessConsoleSize struct {
	Height uint16 `json:"Height,omitempty"`
	Width  uint16 `json:"Width,omitempty"`
}

// ProcessCloseHandle specifies which standard stream handle to close ("StdIn", "StdOut", "StdErr").
type ProcessCloseHandle struct {
	Handle string `json:"Handle,omitempty"`
}

// ModifySettingRequest is sent via HcsModifyComputeSystem for runtime updates.
type ModifySettingRequest struct {
	ResourcePath string `json:"ResourcePath,omitempty"`
	RequestType  string `json:"RequestType,omitempty"`
	Settings     any    `json:"Settings,omitempty"`
	GuestRequest any    `json:"GuestRequest,omitempty"`
}

// ComputeSystemQuery filters systems returned by HcsEnumerateComputeSystems.
type ComputeSystemQuery struct {
	IDs    []string `json:"Ids,omitempty"`
	Names  []string `json:"Names,omitempty"`
	Types  []string `json:"Types,omitempty"`
	Owners []string `json:"Owners,omitempty"`
}

// PropertyQuery specifies which optional property sections HcsGetComputeSystemProperties should return.
type PropertyQuery struct {
	PropertyTypes []string `json:"PropertyTypes,omitempty"`
}

// ComputeSystemProperties describes a compute system returned by HcsEnumerateComputeSystems or HcsGetComputeSystemProperties.
type ComputeSystemProperties struct {
	ID         string                 `json:"Id,omitempty"`
	SystemType string                 `json:"SystemType,omitempty"`
	RuntimeOs  string                 `json:"RuntimeOs,omitempty"`
	Owner      string                 `json:"Owner,omitempty"`
	State      string                 `json:"State,omitempty"`
	RuntimeId  string                 `json:"RuntimeId,omitempty"`
	Statistics *Statistics            `json:"Statistics,omitempty"`
	Memory     *MemoryInformationForVM `json:"Memory,omitempty"`
}

// Statistics contains HCS v2 runtime resource counters returned when PropertyTypes includes "Statistics".
type Statistics struct {
	Timestamp          time.Time       `json:"Timestamp,omitempty"`
	ContainerStartTime time.Time       `json:"ContainerStartTime,omitempty"`
	Uptime100ns        uint64          `json:"Uptime100ns,omitempty"`
	Processor          *ProcessorStats `json:"Processor,omitempty"`
	Memory             *MemoryStats    `json:"Memory,omitempty"`
	Storage            *StorageStats   `json:"Storage,omitempty"`
}

// ProcessorStats reports cumulative CPU time in 100-nanosecond ticks.
type ProcessorStats struct {
	TotalRuntime100ns  uint64 `json:"TotalRuntime100ns,omitempty"`
	RuntimeUser100ns   uint64 `json:"RuntimeUser100ns,omitempty"`
	RuntimeKernel100ns uint64 `json:"RuntimeKernel100ns,omitempty"`
}

// MemoryStats reports container memory commit and private working set in bytes.
type MemoryStats struct {
	MemoryUsageCommitBytes            uint64 `json:"MemoryUsageCommitBytes,omitempty"`
	MemoryUsageCommitPeakBytes        uint64 `json:"MemoryUsageCommitPeakBytes,omitempty"`
	MemoryUsagePrivateWorkingSetBytes uint64 `json:"MemoryUsagePrivateWorkingSetBytes,omitempty"`
}

// StorageStats reports container disk read/write I/O counts and bytes.
type StorageStats struct {
	ReadCountNormalized  uint64 `json:"ReadCountNormalized,omitempty"`
	ReadSizeBytes        uint64 `json:"ReadSizeBytes,omitempty"`
	WriteCountNormalized uint64 `json:"WriteCountNormalized,omitempty"`
	WriteSizeBytes       uint64 `json:"WriteSizeBytes,omitempty"`
}

// MemoryInformationForVM reports Hyper-V Utility VM memory allocation details when PropertyTypes includes "Memory".
type MemoryInformationForVM struct {
	VirtualNodeCount     uint32       `json:"VirtualNodeCount,omitempty"`
	VirtualMachineMemory *VMMemoryInfo `json:"VirtualMachineMemory,omitempty"`
}

// VMMemoryInfo reports assigned/available memory (in MiB) of a Hyper-V Utility VM.
type VMMemoryInfo struct {
	AvailableMemory       int32  `json:"AvailableMemory,omitempty"`
	AvailableMemoryBuffer int32  `json:"AvailableMemoryBuffer,omitempty"`
	ReservedMemory        uint64 `json:"ReservedMemory,omitempty"`
	AssignedMemory        uint64 `json:"AssignedMemory,omitempty"`
}

// --- VirtualMachine (UVM) schema2 types for Hyper-V v2 hosting systems ---

const (
	// VSMBSharePrefix is the guest path prefix for VSMB shares inside a Windows Utility VM.
	VSMBSharePrefix = `\\?\VMSMB\VSMB-{dcc079ae-60ba-4d07-847c-3493609c0870}\`

	// ScsiController0GUID is the canonical V5 GUID for WCOW SCSI controller 0 (matching hcsshim).
	ScsiController0GUID = "df6d0690-79e5-55b6-a5ec-c1e2f77f580a"

	// HCS v2 ModifyComputeSystem resource paths.
	ResourcePathVSMBShares            = "VirtualMachine/Devices/VirtualSmb/Shares"
	ResourcePathSCSIAttachmentFmt     = "VirtualMachine/Devices/Scsi/%s/Attachments/%d"
	ResourcePathNetworkAdapterFmt     = "VirtualMachine/Devices/NetworkAdapters/%s"
	ResourcePathSiloMappedDirectories = "Container/MappedDirectories"

	// HCS v2 ModifyComputeSystem request types.
	RequestTypeAdd    = "Add"
	RequestTypeRemove = "Remove"
	RequestTypePreAdd = "PreAdd"
	RequestTypeUpdate = "Update"

	// GCS guest resource types.
	GuestResourceCombinedLayers    = "CombinedLayers"
	GuestResourceMappedVirtualDisk = "MappedVirtualDisk"
	GuestResourceNetwork           = "Network"
	GuestResourceNetworkNamespace  = "NetworkNamespace"
)

// HostedSystem wraps a Container hosted inside a Hyper-V Utility VM (HCS v2 Xenon).
type HostedSystem struct {
	SchemaVersion *Version   `json:"SchemaVersion,omitempty"`
	Container     *Container `json:"Container,omitempty"`
}

// GuestModificationRequest is sent inside ModifySettingRequest.GuestRequest to the UVM GCS.
type GuestModificationRequest struct {
	RequestType  string `json:"RequestType,omitempty"`
	ResourceType string `json:"ResourceType,omitempty"`
	Settings     any    `json:"Settings,omitempty"`
}

// WCOWCombinedLayers combines read-only VSMB layers with the SCSI scratch disk inside a WCOW UVM.
type WCOWCombinedLayers struct {
	ContainerRootPath string  `json:"ContainerRootPath,omitempty"`
	Layers            []Layer `json:"Layers,omitempty"`
	ScratchPath       string  `json:"ScratchPath,omitempty"`
	FilterType        string  `json:"FilterType,omitempty"`
}

// WCOWMappedVirtualDisk mounts a SCSI LUN at ContainerPath inside a WCOW UVM.
type WCOWMappedVirtualDisk struct {
	ContainerPath string `json:"ContainerPath,omitempty"`
	Lun           int32  `json:"Lun,omitempty"`
}

// NetworkAdapter configures a Hyper-V virtual NIC attached to an HCN endpoint.
type NetworkAdapter struct {
	EndpointId string `json:"EndpointId,omitempty"`
	MacAddress string `json:"MacAddress,omitempty"`
}

// NetworkModifyRequest configures a guest network adapter inside a WCOW UVM.
type NetworkModifyRequest struct {
	AdapterId   string `json:"AdapterId,omitempty"`
	RequestType string `json:"RequestType,omitempty"`
	Settings    any    `json:"Settings,omitempty"`
}

// RegistryChanges specifies registry tweaks applied when booting a Windows UVM.
type RegistryChanges struct {
	AddValues []RegistryValue `json:"AddValues,omitempty"`
}

type RegistryValue struct {
	Key        *RegistryKey `json:"Key,omitempty"`
	Name       string       `json:"Name,omitempty"`
	Type       string       `json:"Type,omitempty"`
	DWordValue uint32       `json:"DWordValue,omitempty"`
}

type RegistryKey struct {
	Hive string `json:"Hive,omitempty"`
	Name string `json:"Name,omitempty"`
}

// VirtualMachine defines a Hyper-V Utility VM in HCS v2.
type VirtualMachine struct {
	StopOnReset     bool                  `json:"StopOnReset,omitempty"`
	Chipset         *Chipset              `json:"Chipset,omitempty"`
	ComputeTopology *Topology             `json:"ComputeTopology,omitempty"`
	Devices         *VirtualMachineDevice `json:"Devices,omitempty"`
	StorageQoS      *StorageQoS           `json:"StorageQoS,omitempty"`
	GuestState      *GuestState           `json:"GuestState,omitempty"`
	RegistryChanges *RegistryChanges      `json:"RegistryChanges,omitempty"`
	GuestConnection *GuestConnection      `json:"GuestConnection,omitempty"`
}

type Chipset struct {
	Uefi *Uefi `json:"Uefi,omitempty"`
}

type Uefi struct {
	BootThis *UefiBootEntry `json:"BootThis,omitempty"`
}

type UefiBootEntry struct {
	DevicePath     string `json:"DevicePath,omitempty"`
	DeviceType     string `json:"DeviceType,omitempty"`
	DiskNumber     uint16 `json:"DiskNumber,omitempty"`
	OptionalData   string `json:"OptionalData,omitempty"`
	VmbFsBoot      bool   `json:"VmbFsBoot,omitempty"`
}

type Topology struct {
	Memory    *VMMemory    `json:"Memory,omitempty"`
	Processor *VMProcessor `json:"Processor,omitempty"`
}

type VMMemory struct {
	SizeInMB                  uint64 `json:"SizeInMB,omitempty"`
	AllowOvercommit           bool   `json:"AllowOvercommit,omitempty"`
	EnableDeferredCommit      bool   `json:"EnableDeferredCommit,omitempty"`
	EnableColdHint            bool   `json:"EnableColdHint,omitempty"`
	LowMMIOGapInMB            uint64 `json:"LowMMIOGapInMB,omitempty"`
	HighMMIOBaseInMB          uint64 `json:"HighMMIOBaseInMB,omitempty"`
	HighMMIOGapInMB           uint64 `json:"HighMMIOGapInMB,omitempty"`
}

type VMProcessor struct {
	Count                          int32  `json:"Count,omitempty"`
	Limit                          uint64 `json:"Limit,omitempty"`
	Weight                         uint64 `json:"Weight,omitempty"`
	ExposeVirtualizationExtensions bool   `json:"ExposeVirtualizationExtensions,omitempty"`
}

type VirtualMachineDevice struct {
	Scsi       map[string]Scsi `json:"Scsi,omitempty"`
	VirtualSmb *VirtualSmb     `json:"VirtualSmb,omitempty"`
	HvSocket   *HvSocket2      `json:"HvSocket,omitempty"`
}

type Scsi struct {
	Attachments map[string]Attachment `json:"Attachments,omitempty"`
}

type Attachment struct {
	Path                  string `json:"Path,omitempty"`
	Type                  string `json:"Type,omitempty"`
	ReadOnly              bool   `json:"ReadOnly,omitempty"`
	NoWriteHardening      bool   `json:"NoWriteHardening,omitempty"`
	SupportCompressed     bool   `json:"SupportCompressed,omitempty"`
	SupportEncryptedFile  bool   `json:"SupportEncryptedFile,omitempty"`
	IgnoreFlushes         bool   `json:"IgnoreFlushes,omitempty"`
}

type VirtualSmb struct {
	Shares                   []VirtualSmbShare `json:"Shares,omitempty"`
	DirectFileMappingInMB    uint64            `json:"DirectFileMappingInMB,omitempty"`
}

type VirtualSmbShare struct {
	Name    string                  `json:"Name,omitempty"`
	Path    string                  `json:"Path,omitempty"`
	Options *VirtualSmbShareOptions `json:"Options,omitempty"`
}

type VirtualSmbShareOptions struct {
	ReadOnly                    bool `json:"ReadOnly,omitempty"`
	ShareRead                   bool `json:"ShareRead,omitempty"`
	CacheIo                     bool `json:"CacheIo,omitempty"`
	NoOplocks                   bool `json:"NoOplocks,omitempty"`
	TakeBackupPrivilege         bool `json:"TakeBackupPrivilege,omitempty"`
	UseShareRootIdentityAsOwner bool `json:"UseShareRootIdentityAsOwner,omitempty"`
	NoDirectmap                 bool `json:"NoDirectmap,omitempty"`
	NoLocks                     bool `json:"NoLocks,omitempty"`
	NoDirnotify                 bool `json:"NoDirnotify,omitempty"`
	PseudoOplocks               bool `json:"PseudoOplocks,omitempty"`
	PseudoDirnotify             bool `json:"PseudoDirnotify,omitempty"`
	SingleFileMapping           bool `json:"SingleFileMapping,omitempty"`
}

type HvSocket2 struct {
	HvSocketConfig *HvSocketSystemConfig `json:"HvSocketConfig,omitempty"`
}

type HvSocketSystemConfig struct {
	DefaultBindSecurityDescriptor    string `json:"DefaultBindSecurityDescriptor,omitempty"`
	DefaultConnectSecurityDescriptor string `json:"DefaultConnectSecurityDescriptor,omitempty"`
}

type GuestState struct {
	GuestStateFilePath    string `json:"GuestStateFilePath,omitempty"`
	RuntimeStateFilePath  string `json:"RuntimeStateFilePath,omitempty"`
	GuestStateTransient   bool   `json:"GuestStateTransient,omitempty"`
	RuntimeStateTransient bool   `json:"RuntimeStateTransient,omitempty"`
}

type GuestConnection struct {
	UseVsock                   bool `json:"UseVsock,omitempty"`
	UseConnectedSuspend        bool `json:"UseConnectedSuspend,omitempty"`
}
