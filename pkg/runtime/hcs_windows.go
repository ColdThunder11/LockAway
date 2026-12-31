//go:build windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	winio "github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/computestorage"
	"github.com/Microsoft/hcsshim/hcn"
	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"github.com/Microsoft/hcsshim/pkg/ociwclayer"

	"github.com/coldthunder11/lockaway/pkg/hcsv2"
	"github.com/coldthunder11/lockaway/pkg/netpolicy"
	"github.com/coldthunder11/lockaway/pkg/types"
)

const (
	// OwnerName tags every HCS compute system created by LockAway so orphan cleanup
	// only ever touches LockAway-owned containers.
	OwnerName = "lockaway"

	defaultTerminateWait = 10 * time.Second
	pipeDrainGrace       = 2 * time.Second
)

type sharedCimMount struct {
	volumePath string
	layerID    string
	refs       int
}

// HCSRuntime directly invokes the Windows Host Compute Service (vmcompute.dll) via native HCS v2 (Schema 2.1):
//   - Process isolation: HCS v2 server silo with CimFS + UnionFS read-only image layers,
//     GPU device mapping (AssignedDevices), HCN networking, and zero-downtime Bind Filter mounts.
//   - Hyper-V isolation: HCS v2 Utility VM (VmbFS boot + built-in GCS bridge) hosting a WCOW
//     container with VSMB layers, SCSI scratch VHDX, HCN networking, and zero-downtime VSMB
//     hot-mount/hot-unmount.
type HCSRuntime struct {
	sandboxesDir string
	owner        string
	networkName  string
	netMgr       *netpolicy.Manager

	cimMu     sync.Mutex
	cimMounts map[string]*sharedCimMount
}

// HCSRuntimeOption configures an HCSRuntime instance.
type HCSRuntimeOption func(*HCSRuntime)

// WithNetworkName specifies the HNS/HCN network name used when EnableNetwork is true (default "nat").
func WithNetworkName(name string) HCSRuntimeOption {
	return func(r *HCSRuntime) {
		if strings.TrimSpace(name) != "" {
			r.networkName = name
		}
	}
}

// NewHCSRuntime creates a native Windows HCS runtime storing per-container scratch
// layers under <dataDir>/sandboxes.
func NewHCSRuntime(dataDir string, opts ...HCSRuntimeOption) (*HCSRuntime, error) {
	absRoot, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve runtime data dir %q: %w", dataDir, err)
	}
	sandboxesDir := filepath.Join(absRoot, "sandboxes")
	if err := os.MkdirAll(sandboxesDir, 0o755); err != nil {
		return nil, fmt.Errorf("create sandboxes dir: %w", err)
	}

	r := &HCSRuntime{
		sandboxesDir: sandboxesDir,
		owner:        OwnerName,
		networkName:  "nat",
		cimMounts:    make(map[string]*sharedCimMount),
	}
	for _, opt := range opts {
		opt(r)
	}
	r.netMgr = netpolicy.NewManager(r.networkName)
	return r, nil
}

// acquireCimMount returns a shared read-only CimFS volume for cimPath, mounting it once and
// incrementing its reference count across concurrent Process-isolated containers using the same image.
func (r *HCSRuntime) acquireCimMount(cimPath string) (volumePath, layerID string, err error) {
	key := strings.ToLower(filepath.Clean(cimPath))
	r.cimMu.Lock()
	defer r.cimMu.Unlock()

	if existing, ok := r.cimMounts[key]; ok && existing.refs > 0 {
		existing.refs++
		return existing.volumePath, existing.layerID, nil
	}

	volGUID, err := guid.NewV4()
	if err != nil {
		return "", "", fmt.Errorf("generate CimFS volume GUID: %w", err)
	}
	vol, err := cimfs.Mount(cimPath, volGUID, 0)
	if err != nil {
		return "", "", fmt.Errorf("cimfs Mount(%s): %w", cimPath, err)
	}
	lid := strings.TrimSuffix(strings.TrimPrefix(vol, `\\?\Volume{`), `}\`)
	r.cimMounts[key] = &sharedCimMount{
		volumePath: vol,
		layerID:    lid,
		refs:       1,
	}
	return vol, lid, nil
}

// releaseCimMount decrements the reference count for cimPath and unmounts the CimFS volume
// once no containers reference it.
func (r *HCSRuntime) releaseCimMount(cimPath string) error {
	if cimPath == "" {
		return nil
	}
	key := strings.ToLower(filepath.Clean(cimPath))
	r.cimMu.Lock()
	entry, ok := r.cimMounts[key]
	if !ok {
		r.cimMu.Unlock()
		return nil
	}
	entry.refs--
	if entry.refs > 0 {
		r.cimMu.Unlock()
		return nil
	}
	delete(r.cimMounts, key)
	vol := entry.volumePath
	r.cimMu.Unlock()
	return cimfs.Unmount(vol)
}

// SharedCimMountCount returns the number of currently active shared CimFS volumes and total refcount
// (primarily for diagnostics and tests).
func (r *HCSRuntime) SharedCimMountCount() (volumes int, totalRefs int) {
	r.cimMu.Lock()
	defer r.cimMu.Unlock()
	for _, entry := range r.cimMounts {
		volumes++
		totalRefs += entry.refs
	}
	return volumes, totalRefs
}

// Close shuts down shared runtime background services (DNS interceptor and any shared CimFS volumes).
func (r *HCSRuntime) Close() error {
	var errs []error
	if r.netMgr != nil {
		if err := r.netMgr.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	r.cimMu.Lock()
	remaining := r.cimMounts
	r.cimMounts = make(map[string]*sharedCimMount)
	r.cimMu.Unlock()
	for _, entry := range remaining {
		if err := cimfs.Unmount(entry.volumePath); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

var (
	hostOSOnce       sync.Once
	cachedHostOSInfo HostOSInfo

	cimSupportOnce     sync.Once
	cachedCimSupported bool
)

func getCachedHostOS() HostOSInfo {
	hostOSOnce.Do(func() {
		cachedHostOSInfo = DetectHostOS()
	})
	return cachedHostOSInfo
}

func isCachedCimFSSupported() bool {
	cimSupportOnce.Do(func() {
		cachedCimSupported = cimfs.IsCimFSSupported()
	})
	return cachedCimSupported
}

// Create provisions a fresh scratch layer and starts a Windows container in either
// Process isolation (native HCS v2) or Hyper-V isolation (Utility VM).
func (r *HCSRuntime) Create(ctx context.Context, opts CreateOptions) (ContainerHandle, error) {
	if opts.ID == "" {
		return nil, errors.New("container ID cannot be empty")
	}
	if opts.Image == nil || (len(opts.Image.LayerPaths) == 0 && opts.Image.CimPath == "") {
		return nil, errors.New("image layer paths cannot be empty")
	}
	if err := opts.Isolation.Validate(); err != nil {
		return nil, err
	}
	if err := CheckImageCompatibility(getCachedHostOS(), opts.Isolation, opts.Image.OSVersion); err != nil {
		return nil, err
	}
	if opts.Isolation == types.IsolationHyperV {
		if opts.Image.UtilityVMPath == "" {
			return nil, fmt.Errorf("image %q has no UtilityVM directory required for Hyper-V isolation", opts.Image.Reference)
		}
		return r.createHyperVV2(ctx, opts)
	}
	return r.createProcessV2(ctx, opts)
}

// createProcessV2 launches a Process-isolated container using native HCS v2 (Schema 2.1),
type netProvisionRes struct {
	handle *netpolicy.EndpointHandle
	err    error
}

func (r *HCSRuntime) startAsyncNetProvision(opts CreateOptions) (chan netProvisionRes, error) {
	effNetPolicy, err := netpolicy.ResolveEffectivePolicy(opts.EnableNetwork, opts.NetworkPolicy)
	if err != nil {
		return nil, fmt.Errorf("invalid network policy: %w", err)
	}
	if opts.NetworkBandwidthMax > 0 && effNetPolicy.MaxOutboundBandwidthBytes == 0 {
		effNetPolicy.MaxOutboundBandwidthBytes = opts.NetworkBandwidthMax
	}
	if effNetPolicy.Mode == types.NetworkModeNone {
		return nil, nil
	}
	ch := make(chan netProvisionRes, 1)
	go func() {
		nh, nErr := r.netMgr.ProvisionEndpoint(opts.ID, effNetPolicy)
		ch <- netProvisionRes{handle: nh, err: nErr}
	}()
	return ch, nil
}

func modifySiloMappedDir(ctx context.Context, sys *hcsv2.System, reqType, guestPath, containerPath string, readOnly bool) error {
	return sys.Modify(ctx, &hcsv2.ModifySettingRequest{
		RequestType:  reqType,
		ResourcePath: hcsv2.ResourcePathSiloMappedDirectories,
		Settings: hcsv2.MappedDirectory{
			HostPath:      guestPath,
			ContainerPath: containerPath,
			ReadOnly:      readOnly,
		},
	})
}

// supporting CimFS + UnionFS read-only layers, GPU AssignedDevices, HCN networking,
// and live Bind Filter directory mounts.
func (r *HCSRuntime) createProcessV2(ctx context.Context, opts CreateOptions) (ContainerHandle, error) {
	driverInfo := hcsshim.DriverInfo{
		Flavour: 1,
		HomeDir: r.sandboxesDir,
	}
	scratchPath := filepath.Join(r.sandboxesDir, opts.ID)
	parentLayers := opts.Image.LayerPaths

	useCimFS := false
	if opts.Image.CimPath != "" && isCachedCimFSSupported() {
		if _, err := os.Stat(opts.Image.CimPath); err == nil {
			useCimFS = true
		}
	}

	netCh, err := r.startAsyncNetProvision(opts)
	if err != nil {
		return nil, err
	}

	var (
		cimPath        string
		cimVolume      string
		cimLayerID     string
		layerActivated bool
		layerPrepared  bool
		unionAttached  bool
		volumePath     string
		netHandle      *netpolicy.EndpointHandle
		v2Sys          *hcsv2.System
	)

	cleanupOnError := func() {
		if v2Sys != nil {
			_ = v2Sys.Terminate(context.Background(), defaultTerminateWait)
			_ = v2Sys.Close()
		}
		if netCh != nil && netHandle == nil {
			res := <-netCh
			netCh = nil
			netHandle = res.handle
		}
		if netHandle != nil {
			_ = netHandle.Release()
		}
		if unionAttached && volumePath != "" {
			_ = computestorage.DetachOverlayFilter(context.Background(), volumePath, "UnionFS")
		}
		if layerPrepared {
			_ = hcsshim.UnprepareLayer(driverInfo, opts.ID)
		}
		if layerActivated {
			_ = hcsshim.DeactivateLayer(driverInfo, opts.ID)
		}
		if cimPath != "" {
			_ = r.releaseCimMount(cimPath)
		}
		_ = hcsshim.DestroyLayer(driverInfo, opts.ID)
		_ = os.RemoveAll(scratchPath)
	}

	// Step 1: If using CimFS, acquire (or reuse) the shared read-only .cim volume.
	if useCimFS {
		vol, lid, err := r.acquireCimMount(opts.Image.CimPath)
		if err != nil {
			return nil, err
		}
		cimPath = opts.Image.CimPath
		cimVolume = vol
		cimLayerID = lid
	}

	// Step 2: Create writable scratch layer (sandbox.vhdx).
	// For CimFS, if wcifs parentLayers exist we pass them (for Hives/base metadata), else the mounted CIM volume.
	scratchParents := parentLayers
	if len(scratchParents) == 0 && cimVolume != "" {
		scratchParents = []string{cimVolume}
	}
	if err := hcsshim.CreateScratchLayer(driverInfo, opts.ID, "", scratchParents); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcs CreateScratchLayer (%s): %w", opts.ID, err)
	}

	if opts.ScratchSizeGB > 0 {
		_ = winio.EnableProcessPrivileges([]string{"SeManageVolumePrivilege"})
		sizeBytes := opts.ScratchSizeGB * 1024 * 1024 * 1024
		if err := hcsshim.ExpandScratchSize(driverInfo, opts.ID, sizeBytes); err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("hcs ExpandScratchSize (%d GB): %w", opts.ScratchSizeGB, err)
		}
	}

	// Step 3: Activate scratch VHDX and attach either UnionFS (CimFS) or WCIFS (legacy layers).
	if err := hcsshim.ActivateLayer(driverInfo, opts.ID); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcs ActivateLayer (%s): %w", opts.ID, err)
	}
	layerActivated = true

	var v2Layers []hcsv2.Layer
	if useCimFS {
		vp, err := hcsshim.GetLayerMountPath(driverInfo, opts.ID)
		if err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("hcs GetLayerMountPath (%s): %w", opts.ID, err)
		}
		volumePath = vp

		// Match Microsoft hcsshim's exact mountProcessIsolatedCimLayersCommon flow:
		// attach UnionFS filter pointing at <cimVolume>\Files.
		layerData := computestorage.LayerData{
			FilterType: "UnionFS",
			Layers: []computestorage.Layer{
				{
					Id:   cimLayerID,
					Path: filepath.Join(cimVolume, "Files"),
				},
			},
		}
		if err := computestorage.AttachOverlayFilter(ctx, volumePath, layerData); err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("computestorage AttachOverlayFilter(UnionFS, %s): %w", opts.ID, err)
		}
		unionAttached = true

		// Ensure HCS's BindFilter can bind host syscall-table DLLs (win32u.dll, wow64*.dll)
		// onto UnionFS-backed containers when host and image LCU revisions differ.
		materializeUnionFSHostBindTargets(volumePath)

		v2Layers = []hcsv2.Layer{
			{
				Id:   cimLayerID,
				Path: cimVolume,
			},
		}
	} else {
		if err := hcsshim.PrepareLayer(driverInfo, opts.ID, parentLayers); err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("hcs PrepareLayer (%s): %w", opts.ID, err)
		}
		layerPrepared = true

		vp, err := hcsshim.GetLayerMountPath(driverInfo, opts.ID)
		if err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("hcs GetLayerMountPath (%s): %w", opts.ID, err)
		}
		volumePath = vp

		hcsLayers, err := buildHCSv2Layers(parentLayers)
		if err != nil {
			cleanupOnError()
			return nil, err
		}
		v2Layers = hcsLayers
	}

	// HCS v2 Process container Storage.Path must end with a trailing backslash (\\?\Volume{GUID}\).
	storagePath := volumePath
	if !strings.HasSuffix(storagePath, `\`) {
		storagePath += `\`
	}

	// Step 4: Normalize requested host directory mounts.
	mappedDirs, v2Mounts, err := buildMappedDirs(opts.Mounts)
	if err != nil {
		cleanupOnError()
		return nil, err
	}

	if err := types.ValidateResourceLimits(types.IsolationProcess, opts.MemoryMB, opts.CPUCount, opts.CPUMaximum, opts.CPUWeight, opts.StorageIOPSMax, opts.StorageBandwidthMax); err != nil {
		cleanupOnError()
		return nil, err
	}

	var storageQoS *hcsv2.StorageQoS
	if opts.StorageIOPSMax > 0 || opts.StorageBandwidthMax > 0 {
		storageQoS = &hcsv2.StorageQoS{
			IopsMaximum:      opts.StorageIOPSMax,
			BandwidthMaximum: opts.StorageBandwidthMax,
		}
	}

	containerDoc := &hcsv2.Container{
		GuestOs: &hcsv2.GuestOs{
			HostName: SanitizeHostname(opts.Hostname, opts.ID),
		},
		Storage: &hcsv2.Storage{
			Layers: v2Layers,
			Path:   storagePath,
			QoS:    storageQoS,
		},
		MappedDirectories: v2Mounts,
	}

	if opts.MemoryMB > 0 {
		containerDoc.Memory = &hcsv2.Memory{
			SizeInMB: uint64(opts.MemoryMB),
		}
	}
	if opts.CPUCount > 0 || opts.CPUMaximum > 0 || opts.CPUWeight > 0 {
		containerDoc.Processor = &hcsv2.Processor{
			Count:   int32(opts.CPUCount),
			Maximum: opts.CPUMaximum,
			Weight:  opts.CPUWeight,
		}
	}

	// Step 5: Optional GPU mapping via HCS v2 AssignedDevices.
	if opts.EnableGPU || len(opts.GPUDeviceIDs) > 0 {
		containerDoc.AssignedDevices = buildGPUDevices(opts.EnableGPU, opts.GPUDeviceIDs)
	}

	// Step 6: Collect parallel HCN v2 networking result (started concurrently with storage setup).
	if netCh != nil {
		res := <-netCh
		netCh = nil
		if res.err != nil {
			cleanupOnError()
			return nil, res.err
		}
		netHandle = res.handle
		containerDoc.Networking = &hcsv2.Networking{
			Namespace: netHandle.NamespaceID,
		}
	}

	if err := ctx.Err(); err != nil {
		cleanupOnError()
		return nil, err
	}

	// Step 7: Create & start native HCS v2 ComputeSystem.
	doc := &hcsv2.ComputeSystem{
		Owner:                             r.owner,
		SchemaVersion:                     hcsv2.SchemaV21(),
		Container:                         containerDoc,
		ShouldTerminateOnLastHandleClosed: true,
	}

	sys, err := hcsv2.CreateComputeSystem(ctx, opts.ID, doc)
	if err != nil {
		cleanupOnError()
		if strings.Contains(strings.ToLower(err.Error()), "not supported") {
			return nil, fmt.Errorf("hcsv2 CreateComputeSystem (isolation=process): %w (hint: verify Windows optional feature 'Containers' is enabled and host has been rebooted; run `lockaway doctor`)", err)
		}
		return nil, fmt.Errorf("hcsv2 CreateComputeSystem (isolation=process): %w", err)
	}
	v2Sys = sys

	if err := v2Sys.Start(ctx); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcsv2 System.Start (isolation=process): %w", err)
	}

	return &hcsContainer{
		rt:               r,
		id:               opts.ID,
		isolation:        types.IsolationProcess,
		driverInfo:       driverInfo,
		scratchPath:      scratchPath,
		volumePath:       volumePath,
		useCimFS:         useCimFS,
		cimPath:          cimPath,
		cimVolume:        cimVolume,
		mounts:           mappedDirs,
		dynamicBindRoots: make(map[string]string),
		parentLayers:     append([]string(nil), parentLayers...),
		netHandle:        netHandle,
		v2System:         v2Sys,
	}, nil
}

// createHyperVV2 launches a Hyper-V isolated Windows container using native HCS v2 (Schema 2.1):
// boots a Utility VM (VmbFS + HCS-managed GCS bridge), attaches read-only image layers and host
// mounts via VSMB, attaches sandbox.vhdx over SCSI LUN 1, combines layers in the UVM, and starts
// a hosted WCOW container with zero-downtime VSMB hot-mount/hot-unmount support.
func (r *HCSRuntime) createHyperVV2(ctx context.Context, opts CreateOptions) (ContainerHandle, error) {
	driverInfo := hcsshim.DriverInfo{
		Flavour: 1,
		HomeDir: r.sandboxesDir,
	}
	scratchPath := filepath.Join(r.sandboxesDir, opts.ID)
	parentLayers := opts.Image.LayerPaths
	uvmID := opts.ID + "-uvm"

	// Validate inputs upfront before touching disk or HCN.
	if err := types.ValidateResourceLimits(types.IsolationHyperV, opts.MemoryMB, opts.CPUCount, opts.CPUMaximum, opts.CPUWeight, opts.StorageIOPSMax, opts.StorageBandwidthMax); err != nil {
		return nil, err
	}
	mappedDirs, _, err := buildMappedDirs(opts.Mounts)
	if err != nil {
		return nil, err
	}
	netCh, err := r.startAsyncNetProvision(opts)
	if err != nil {
		return nil, err
	}

	var (
		scratchCreated bool
		netHandle      *netpolicy.EndpointHandle
		uvmSys         *hcsv2.System
		ctrSys         *hcsv2.System
	)

	cleanupOnError := func() {
		if ctrSys != nil {
			_ = ctrSys.Terminate(context.Background(), defaultTerminateWait)
			_ = ctrSys.Close()
		}
		if uvmSys != nil {
			_ = uvmSys.Terminate(context.Background(), defaultTerminateWait)
			_ = uvmSys.Close()
		}
		if netCh != nil && netHandle == nil {
			res := <-netCh
			netCh = nil
			netHandle = res.handle
		}
		if netHandle != nil {
			_ = netHandle.Release()
		}
		if scratchCreated {
			_ = hcsshim.DestroyLayer(driverInfo, opts.ID)
		}
		_ = os.RemoveAll(scratchPath)
	}

	// Step 1 & 2 (Parallel): Create container scratch VHDX and copy Utility VM template VHDX concurrently,
	// then grant the Hyper-V VM account access to both VHDX files.
	ctrScratchVHDX := filepath.Join(scratchPath, "sandbox.vhdx")
	vmScratchPath := filepath.Join(scratchPath, "vm", "sandbox.vhdx")

	var (
		prepWG     sync.WaitGroup
		scratchErr error
		vmCopyErr  error
	)
	prepWG.Add(2)
	go func() {
		defer prepWG.Done()
		if err := hcsshim.CreateScratchLayer(driverInfo, opts.ID, "", parentLayers); err != nil {
			scratchErr = fmt.Errorf("hcs CreateScratchLayer (%s): %w", opts.ID, err)
			return
		}
		if opts.ScratchSizeGB > 0 {
			_ = winio.EnableProcessPrivileges([]string{"SeManageVolumePrivilege"})
			sizeBytes := opts.ScratchSizeGB * 1024 * 1024 * 1024
			if err := hcsshim.ExpandScratchSize(driverInfo, opts.ID, sizeBytes); err != nil {
				scratchErr = fmt.Errorf("hcs ExpandScratchSize (%d GB): %w", opts.ScratchSizeGB, err)
				return
			}
		}
		if err := hcsv2.GrantVmAccess(uvmID, ctrScratchVHDX); err != nil {
			scratchErr = err
		}
	}()
	go func() {
		defer prepWG.Done()
		if _, err := copySingleFile(filepath.Join(opts.Image.UtilityVMPath, "SystemTemplate.vhdx"), vmScratchPath); err != nil {
			vmCopyErr = fmt.Errorf("prepare UVM scratch VHDX: %w", err)
			return
		}
		if err := hcsv2.GrantVmAccess(uvmID, vmScratchPath); err != nil {
			vmCopyErr = err
		}
	}()
	prepWG.Wait()
	if _, statErr := os.Stat(ctrScratchVHDX); statErr == nil {
		scratchCreated = true
	}
	if scratchErr != nil {
		cleanupOnError()
		return nil, scratchErr
	}
	if vmCopyErr != nil {
		cleanupOnError()
		return nil, vmCopyErr
	}

	// Pre-populate static read-only image layers and initial host mounts directly in the UVM's
	// initial VirtualSmb.Shares list to eliminate N+M sequential post-boot AddVSMB RPCs.
	vsmbCounter := uint64(0)
	nextShareName := func() string {
		vsmbCounter++
		return fmt.Sprintf("s%x", vsmbCounter)
	}

	initialShares := make([]hcsv2.VirtualSmbShare, 0, 1+len(parentLayers)+len(mappedDirs))
	initialShares = append(initialShares, hcsv2.VirtualSmbShare{
		Name: "os",
		Path: filepath.Join(opts.Image.UtilityVMPath, "Files"),
		Options: &hcsv2.VirtualSmbShareOptions{
			ReadOnly:            true,
			ShareRead:           true,
			CacheIo:             true,
			PseudoOplocks:       true,
			TakeBackupPrivilege: true,
		},
	})

	guestLayers := make([]hcsv2.Layer, 0, len(parentLayers))
	for _, lp := range parentLayers {
		shareName := nextShareName()
		initialShares = append(initialShares, hcsv2.VirtualSmbShare{
			Name: shareName,
			Path: lp,
			Options: &hcsv2.VirtualSmbShareOptions{
				ReadOnly:            true,
				ShareRead:           true,
				CacheIo:             true,
				PseudoOplocks:       true,
				TakeBackupPrivilege: true,
			},
		})
		lid, err := hcsshim.NameToGuid(filepath.Base(lp))
		if err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("compute HCS GUID for layer %q: %w", filepath.Base(lp), err)
		}
		guestLayers = append(guestLayers, hcsv2.Layer{
			Id:   lid.ToString(),
			Path: hcsv2.VSMBSharePrefix + shareName,
		})
	}

	vsmbMounts := make(map[string]vsmbMountEntry, len(mappedDirs))
	v2Mounts := make([]hcsv2.MappedDirectory, 0, len(mappedDirs))
	for _, m := range mappedDirs {
		shareName := nextShareName()
		shareOpts := &hcsv2.VirtualSmbShareOptions{}
		if m.ReadOnly {
			shareOpts.ReadOnly = true
			shareOpts.ShareRead = true
			shareOpts.CacheIo = true
			shareOpts.PseudoOplocks = true
		}
		initialShares = append(initialShares, hcsv2.VirtualSmbShare{
			Name:    shareName,
			Path:    m.HostPath,
			Options: shareOpts,
		})
		guestPath := hcsv2.VSMBSharePrefix + shareName
		if normC, nErr := NormalizeContainerFilePath(m.ContainerPath); nErr == nil {
			vsmbMounts[strings.ToLower(normC)] = vsmbMountEntry{
				shareName: shareName,
				guestPath: guestPath,
			}
		}
		v2Mounts = append(v2Mounts, hcsv2.MappedDirectory{
			HostPath:      guestPath,
			ContainerPath: m.ContainerPath,
			ReadOnly:      m.ReadOnly,
		})
	}

	// Step 3: Build & start HCS v2 Utility VM (matching Microsoft hcsshim prepareConfigDoc).
	uvmMemMB := uint64(1024)
	if opts.MemoryMB > 0 {
		uvmMemMB = uint64(opts.MemoryMB) + 256
	}
	uvmCPUs := int32(2)
	if opts.CPUCount > 0 {
		uvmCPUs = int32(opts.CPUCount)
	}
	if maxCPU := int32(goruntime.NumCPU()); maxCPU > 0 && uvmCPUs > maxCPU {
		uvmCPUs = maxCPU
	}
	uvmProc := &hcsv2.VMProcessor{
		Count: uvmCPUs,
	}
	if opts.CPUMaximum > 0 {
		// UVM Processor.Limit uses a 1..100,000 scale (100,000 = 100%), while LockAway's
		// unified cpu_maximum uses 1..10,000 (10,000 = 100%).
		uvmProc.Limit = uint64(opts.CPUMaximum) * 10
	}
	if opts.CPUWeight > 0 {
		uvmProc.Weight = uint64(opts.CPUWeight)
	}
	var uvmStorageQoS *hcsv2.StorageQoS
	if opts.StorageIOPSMax > 0 || opts.StorageBandwidthMax > 0 {
		uvmStorageQoS = &hcsv2.StorageQoS{
			IopsMaximum:      opts.StorageIOPSMax,
			BandwidthMaximum: opts.StorageBandwidthMax,
		}
	}

	uvmDoc := &hcsv2.ComputeSystem{
		Owner:                             r.owner,
		SchemaVersion:                     hcsv2.SchemaV21(),
		ShouldTerminateOnLastHandleClosed: true,
		VirtualMachine: &hcsv2.VirtualMachine{
			StopOnReset:     true,
			GuestConnection: &hcsv2.GuestConnection{},
			StorageQoS:      uvmStorageQoS,
			RegistryChanges: &hcsv2.RegistryChanges{
				AddValues: []hcsv2.RegistryValue{
					{
						Key: &hcsv2.RegistryKey{
							Hive: "System",
							Name: `CurrentControlSet\Services\gns`,
						},
						Name:       "EnableCompartmentNamespace",
						Type:       "DWord",
						DWordValue: 1,
					},
				},
			},
			Chipset: &hcsv2.Chipset{
				Uefi: &hcsv2.Uefi{
					BootThis: &hcsv2.UefiBootEntry{
						DevicePath: `\EFI\Microsoft\Boot\bootmgfw.efi`,
						DeviceType: "VmbFs",
					},
				},
			},
			ComputeTopology: &hcsv2.Topology{
				Memory: &hcsv2.VMMemory{
					SizeInMB:        uvmMemMB,
					AllowOvercommit: true,
				},
				Processor: uvmProc,
			},
			Devices: &hcsv2.VirtualMachineDevice{
				HvSocket: &hcsv2.HvSocket2{
					HvSocketConfig: &hcsv2.HvSocketSystemConfig{
						DefaultBindSecurityDescriptor: "D:P(A;;FA;;;SY)(A;;FA;;;BA)",
					},
				},
				VirtualSmb: &hcsv2.VirtualSmb{
					DirectFileMappingInMB: 1024,
					Shares:                initialShares,
				},
				Scsi: map[string]hcsv2.Scsi{
					hcsv2.ScsiController0GUID: {
						Attachments: map[string]hcsv2.Attachment{
							"0": {
								Path: vmScratchPath,
								Type: "VirtualDisk",
							},
							"1": {
								Path: ctrScratchVHDX,
								Type: "VirtualDisk",
							},
						},
					},
				},
			},
		},
	}

	if err := ctx.Err(); err != nil {
		cleanupOnError()
		return nil, err
	}

	sys, err := hcsv2.CreateComputeSystem(ctx, uvmID, uvmDoc)
	if err != nil {
		cleanupOnError()
		if strings.Contains(strings.ToLower(err.Error()), "not supported") {
			return nil, fmt.Errorf("hcsv2 CreateComputeSystem (isolation=hyperv uvm): %w (hint: verify Windows optional features 'Containers' and 'Microsoft-Hyper-V' are enabled and the host has been rebooted; run `lockaway doctor`)", err)
		}
		return nil, fmt.Errorf("hcsv2 CreateComputeSystem (isolation=hyperv uvm): %w", err)
	}
	uvmSys = sys

	if err := uvmSys.Start(ctx); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcsv2 Start (isolation=hyperv uvm): %w", err)
	}

	// Step 4: Mount pre-attached SCSI 0:1 scratch VHDX inside UVM at c:\mounts\scsi\m1
	// and combine read-only VSMB layers + scratch disk inside UVM (WCIFS).
	const guestScratchPath = `c:\mounts\scsi\m1`
	if err := uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		GuestRequest: hcsv2.GuestModificationRequest{
			RequestType:  hcsv2.RequestTypeAdd,
			ResourceType: hcsv2.GuestResourceMappedVirtualDisk,
			Settings: hcsv2.WCOWMappedVirtualDisk{
				ContainerPath: guestScratchPath,
				Lun:           1,
			},
		},
	}); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcsv2 UVM mount scratch disk: %w", err)
	}

	if err := uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		GuestRequest: hcsv2.GuestModificationRequest{
			RequestType:  hcsv2.RequestTypeAdd,
			ResourceType: hcsv2.GuestResourceCombinedLayers,
			Settings: hcsv2.WCOWCombinedLayers{
				ContainerRootPath: guestScratchPath,
				Layers:            guestLayers,
			},
		},
	}); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcsv2 UVM CombineLayers: %w", err)
	}

	// Step 5: Build hosted WCOW container document (and attach parallel-provisioned HCN networking).
	hostname := SanitizeHostname(opts.Hostname, opts.ID)
	containerDoc := &hcsv2.Container{
		GuestOs: &hcsv2.GuestOs{
			HostName: hostname,
		},
		Storage: &hcsv2.Storage{
			Path:   guestScratchPath,
			Layers: guestLayers,
		},
		MappedDirectories: v2Mounts,
	}
	if opts.MemoryMB > 0 {
		containerDoc.Memory = &hcsv2.Memory{
			SizeInMB: uint64(opts.MemoryMB),
		}
	}
	if opts.CPUCount > 0 {
		containerDoc.Processor = &hcsv2.Processor{
			Count: int32(opts.CPUCount),
		}
	}

	if netCh != nil {
		res := <-netCh
		netCh = nil
		if res.err != nil {
			cleanupOnError()
			return nil, res.err
		}
		netHandle = res.handle
		if err := attachHCNToUVM(ctx, uvmSys, netHandle.EndpointID, netHandle.NamespaceID); err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("hcsv2 UVM attach HCN network: %w", err)
		}
		if err := netHandle.ApplyHyperVPortACLs(); err != nil {
			cleanupOnError()
			return nil, fmt.Errorf("hcsv2 UVM apply Hyper-V port ACLs: %w", err)
		}
		containerDoc.Networking = &hcsv2.Networking{
			Namespace: netHandle.NamespaceID,
		}
	}

	// Step 9: Create & start hosted WCOW container inside the UVM.
	ctrDoc := &hcsv2.ComputeSystem{
		Owner:                             r.owner,
		HostingSystemId:                   uvmID,
		SchemaVersion:                     hcsv2.SchemaV21(),
		ShouldTerminateOnLastHandleClosed: true,
		HostedSystem: &hcsv2.HostedSystem{
			SchemaVersion: hcsv2.SchemaV21(),
			Container:     containerDoc,
		},
	}
	hosted, err := hcsv2.CreateComputeSystem(ctx, opts.ID, ctrDoc)
	if err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcsv2 CreateComputeSystem (isolation=hyperv container): %w", err)
	}
	ctrSys = hosted

	if err := ctrSys.Start(ctx); err != nil {
		cleanupOnError()
		return nil, fmt.Errorf("hcsv2 System.Start (isolation=hyperv container): %w", err)
	}

	return &hcsContainer{
		id:               opts.ID,
		isolation:        types.IsolationHyperV,
		driverInfo:       driverInfo,
		scratchPath:      scratchPath,
		guestScratchPath: guestScratchPath,
		mounts:           mappedDirs,
		dynamicBindRoots: make(map[string]string),
		vsmbMounts:       vsmbMounts,
		vsmbCounter:      vsmbCounter,
		parentLayers:     append([]string(nil), parentLayers...),
		netHandle:        netHandle,
		uvmSystem:        uvmSys,
		v2System:         ctrSys,
	}, nil
}

func addUVMVSMBShare(ctx context.Context, uvmSys *hcsv2.System, shareName, hostPath string, readOnly bool) error {
	opts := &hcsv2.VirtualSmbShareOptions{}
	if readOnly {
		opts.ReadOnly = true
		opts.ShareRead = true
		opts.CacheIo = true
		opts.PseudoOplocks = true
	}
	return uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		RequestType:  hcsv2.RequestTypeAdd,
		ResourcePath: hcsv2.ResourcePathVSMBShares,
		Settings: hcsv2.VirtualSmbShare{
			Name:    shareName,
			Path:    hostPath,
			Options: opts,
		},
	})
}

func removeUVMVSMBShare(ctx context.Context, uvmSys *hcsv2.System, shareName string) error {
	return uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		RequestType:  hcsv2.RequestTypeRemove,
		ResourcePath: hcsv2.ResourcePathVSMBShares,
		Settings: hcsv2.VirtualSmbShare{
			Name: shareName,
		},
	})
}

func attachHCNToUVM(ctx context.Context, uvmSys *hcsv2.System, endpointID, namespaceID string) error {
	hcnNS, err := hcn.GetNamespaceByID(namespaceID)
	if err != nil {
		return fmt.Errorf("get HCN namespace: %w", err)
	}
	hcnEP, err := hcn.GetEndpointByID(endpointID)
	if err != nil {
		return fmt.Errorf("get HCN endpoint: %w", err)
	}
	if err := uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		GuestRequest: hcsv2.GuestModificationRequest{
			RequestType:  hcsv2.RequestTypeAdd,
			ResourceType: hcsv2.GuestResourceNetworkNamespace,
			Settings:     hcnNS,
		},
	}); err != nil {
		return fmt.Errorf("guest add network namespace: %w", err)
	}
	nicGUID, err := guid.NewV4()
	if err != nil {
		return err
	}
	nicID := nicGUID.String()
	if err := uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		GuestRequest: hcsv2.GuestModificationRequest{
			RequestType:  hcsv2.RequestTypeAdd,
			ResourceType: hcsv2.GuestResourceNetwork,
			Settings: hcsv2.NetworkModifyRequest{
				AdapterId:   nicID,
				RequestType: hcsv2.RequestTypePreAdd,
				Settings:    hcnEP,
			},
		},
	}); err != nil {
		return fmt.Errorf("guest pre-add NIC: %w", err)
	}
	if err := uvmSys.Modify(ctx, &hcsv2.ModifySettingRequest{
		RequestType:  hcsv2.RequestTypeAdd,
		ResourcePath: fmt.Sprintf(hcsv2.ResourcePathNetworkAdapterFmt, nicID),
		Settings: hcsv2.NetworkAdapter{
			EndpointId: hcnEP.Id,
			MacAddress: hcnEP.MacAddress,
		},
		GuestRequest: hcsv2.GuestModificationRequest{
			RequestType:  hcsv2.RequestTypeAdd,
			ResourceType: hcsv2.GuestResourceNetwork,
			Settings: hcsv2.NetworkModifyRequest{
				AdapterId:   nicID,
				RequestType: hcsv2.RequestTypeAdd,
			},
		},
	}); err != nil {
		return fmt.Errorf("attach NIC to UVM: %w", err)
	}
	return nil
}

func buildMappedDirs(mounts []types.MountSpec) ([]types.MountSpec, []hcsv2.MappedDirectory, error) {
	mapped := make([]types.MountSpec, 0, len(mounts))
	v2 := make([]hcsv2.MappedDirectory, 0, len(mounts))
	for _, m := range mounts {
		absHost, err := filepath.Abs(m.HostPath)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve mount host path %q: %w", m.HostPath, err)
		}
		mapped = append(mapped, types.MountSpec{
			HostPath:      absHost,
			ContainerPath: m.ContainerPath,
			ReadOnly:      m.ReadOnly,
		})
		v2 = append(v2, hcsv2.MappedDirectory{
			HostPath:      absHost,
			ContainerPath: m.ContainerPath,
			ReadOnly:      m.ReadOnly,
		})
	}
	return mapped, v2, nil
}

func buildGPUDevices(enableAll bool, instancePaths []string) []hcsv2.Device {
	var devs []hcsv2.Device
	if len(instancePaths) > 0 {
		for _, p := range instancePaths {
			trimmed := strings.TrimSpace(p)
			if trimmed == "" {
				continue
			}
			devs = append(devs, hcsv2.Device{
				Type:         hcsv2.DeviceInstanceID,
				LocationPath: trimmed,
			})
		}
		return devs
	}
	if enableAll {
		devs = append(devs, hcsv2.Device{
			InterfaceClassGuid: hcsv2.GPUClassGUID,
		})
	}
	return devs
}

// materializeUnionFSHostBindTargets triggers UnionFS copy-up into the upper scratch VHDX
// for host-bound syscall-table DLLs (win32u.dll and WOW64 thunks).
//
// Background: On Windows Server 2022 (Build 20348), when a process-isolated container image
// has a newer/different LCU revision than the host kernel, HCS uses BindFilter (altitude 409800)
// to redirect win32u.dll to the host's copy so user-mode win32k syscall numbers match the host
// kernel. Under UnionFS (altitude 130850), BindFilter only attaches to targets already
// materialized in the upper NTFS scratch volume; otherwise csrss.exe loads the mismatched
// container win32u.dll and exits with 0xC0000001 (causing HCS_E_TERMINATED 0xC0370106).
// Opening with O_WRONLY (without O_CREATE/O_TRUNC) triggers UnionFS pre-create copy-up for
// existing TrustedInstaller-owned system DLLs (which immediately returns ACCESS_DENIED after
// copy-up, leaving the file intact and harmlessly skipping images like nanoserver where a file
// is absent).
func materializeUnionFSHostBindTargets(volumePath string) {
	targets := []string{
		`Windows\System32\win32u.dll`,
		`Windows\SysWOW64\win32u.dll`,
		`Windows\System32\wow64.dll`,
		`Windows\System32\wow64win.dll`,
		`Windows\System32\wow64cpu.dll`,
	}
	for _, rel := range targets {
		p := filepath.Join(volumePath, rel)
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err == nil {
			_ = f.Close()
		}
	}
}

// CleanupOrphans terminates and removes any leftover LockAway-owned HCS v2 containers,
// Hyper-V Utility VMs, and stale scratch layer directories left behind by hard-killed runs.
func (r *HCSRuntime) CleanupOrphans(ctx context.Context) (int, error) {
	props, err := hcsv2.EnumerateComputeSystems(hcsv2.ComputeSystemQuery{
		Owners: []string{r.owner},
	})
	if err != nil {
		return 0, fmt.Errorf("query HCS compute systems: %w", err)
	}

	driverInfo := hcsshim.DriverInfo{Flavour: 1, HomeDir: r.sandboxesDir}
	seen := make(map[string]bool)
	cleaned := 0

	// Terminate hosted/process containers first, then Hyper-V Utility VMs.
	var containers, vms []hcsv2.ComputeSystemProperties
	for _, p := range props {
		if strings.EqualFold(p.SystemType, "VirtualMachine") {
			vms = append(vms, p)
		} else {
			containers = append(containers, p)
		}
	}
	cleanupScratch := func(id string) error {
		if vp, vpErr := hcsshim.GetLayerMountPath(driverInfo, id); vpErr == nil && vp != "" {
			_ = computestorage.DetachOverlayFilter(ctx, vp, "UnionFS")
		}
		_ = hcsshim.UnprepareLayer(driverInfo, id)
		_ = hcsshim.DeactivateLayer(driverInfo, id)
		_ = hcsshim.DestroyLayer(driverInfo, id)
		return os.RemoveAll(filepath.Join(r.sandboxesDir, id))
	}

	for _, p := range append(containers, vms...) {
		if sys, openErr := hcsv2.OpenComputeSystem(p.ID); openErr == nil {
			_ = sys.Terminate(ctx, defaultTerminateWait)
			_ = sys.Close()
		}
		if !strings.EqualFold(p.SystemType, "VirtualMachine") {
			_ = cleanupScratch(p.ID)
			seen[strings.ToLower(p.ID)] = true
			cleaned++
		}
	}

	// Also sweep leftover scratch directories whose HCS compute systems already exited.
	if entries, err := os.ReadDir(r.sandboxesDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() || seen[strings.ToLower(e.Name())] {
				continue
			}
			if cleanupScratch(e.Name()) == nil {
				cleaned++
			}
		}
	}
	return cleaned, nil
}

func buildHCSv2Layers(layerPaths []string) ([]hcsv2.Layer, error) {
	layers := make([]hcsv2.Layer, 0, len(layerPaths))
	for _, lp := range layerPaths {
		layerID := filepath.Base(lp)
		g, err := hcsshim.NameToGuid(layerID)
		if err != nil {
			return nil, fmt.Errorf("compute HCS GUID for layer %q: %w", layerID, err)
		}
		layers = append(layers, hcsv2.Layer{
			Id:   g.ToString(),
			Path: lp,
		})
	}
	return layers, nil
}

type vsmbMountEntry struct {
	shareName string
	guestPath string
}

type hcsContainer struct {
	rt        *HCSRuntime
	id        string
	isolation types.IsolationMode

	driverInfo       hcsshim.DriverInfo
	scratchPath      string
	volumePath       string
	guestScratchPath string
	useCimFS         bool
	cimPath          string
	cimVolume        string
	parentLayers     []string

	netHandle *netpolicy.EndpointHandle

	// Configurable retention thresholds for finished background processes (0 = defaults).
	maxRetainedExitedProcs int
	exitedProcLogTTL       time.Duration

	mu               sync.Mutex
	cimReleased      bool
	mounts           []types.MountSpec
	dynamicBindRoots map[string]string            // Process mode: lower(containerPath) -> virtRootPath on host volumePath
	vsmbMounts       map[string]vsmbMountEntry    // Hyper-V mode: lower(containerPath) -> VSMB share info
	vsmbCounter      uint64
	bgProcs          map[string]*managedProcess            // Async commands & background daemons
	portForwards     map[string]*portForwardEntry          // Host TCP -> container port forwarders
	fileHelper       *persistentFileHelper                 // Lazy persistent Hyper-V file I/O helper
	reusableShells   map[types.ShellType]*persistentShellSession // Lazy reusable shell channels for fast Exec
	uvmSystem        *hcsv2.System                         // Hyper-V mode: hosting Utility VM
	v2System         *hcsv2.System                // Process or hosted WCOW container
	destroyed        bool
}

func (c *hcsContainer) isDestroyedLocked() bool {
	return c.destroyed || c.v2System == nil
}

func (c *hcsContainer) ID() string {
	return c.id
}

func (c *hcsContainer) Isolation() types.IsolationMode {
	return c.isolation
}

func (c *hcsContainer) releaseCim() error {
	c.mu.Lock()
	if c.cimReleased {
		c.mu.Unlock()
		return nil
	}
	c.cimReleased = true
	cimPath := c.cimPath
	cimVol := c.cimVolume
	rt := c.rt
	c.mu.Unlock()

	if rt != nil && cimPath != "" {
		return rt.releaseCimMount(cimPath)
	}
	if cimVol != "" {
		return cimfs.Unmount(cimVol)
	}
	return nil
}

// Pause suspends compute system execution (CPU scheduling) via HCS v2 HcsPauseComputeSystem.
func (c *hcsContainer) Pause(ctx context.Context) error {
	return c.pauseOrResume(ctx, true)
}

// Resume resumes execution of a previously paused compute system via HCS v2 HcsResumeComputeSystem.
func (c *hcsContainer) Resume(ctx context.Context) error {
	return c.pauseOrResume(ctx, false)
}

func (c *hcsContainer) pauseOrResume(ctx context.Context, pause bool) error {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return fmt.Errorf("container %s is already destroyed", c.id)
	}
	target := c.v2System
	if c.isolation == types.IsolationHyperV && c.uvmSystem != nil {
		target = c.uvmSystem
	}
	c.mu.Unlock()

	op := "Resume"
	var err error
	if pause {
		op = "Pause"
		err = target.Pause(ctx)
	} else {
		err = target.Resume(ctx)
	}
	if err != nil {
		lower := strings.ToLower(err.Error())
		if c.isolation == types.IsolationProcess && (strings.Contains(lower, "not supported") || strings.Contains(lower, "0x80070032") || strings.Contains(lower, "0x80370102")) {
			return fmt.Errorf("unsupported: pause/resume is not supported by this Windows build in process isolation (%w)", err)
		}
		return fmt.Errorf("hcsv2 %s (%s): %w", op, c.id, err)
	}
	return nil
}

// UpdateNetworkPolicy hot-updates the live container's DNS rules, kernel ACLs, and outbound QoS
// without restarting the container.
func (c *hcsContainer) UpdateNetworkPolicy(ctx context.Context, policy *types.NetworkPolicy) error {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return fmt.Errorf("container %s is already destroyed", c.id)
	}
	nh := c.netHandle
	c.mu.Unlock()

	if nh == nil {
		return fmt.Errorf("unsupported: container %s was created with mode=none (no virtual NIC); recreate the environment with networking enabled to apply a network policy", c.id)
	}

	needDNSSwitch, gwIP, err := nh.UpdatePolicy(policy)
	if err != nil {
		return err
	}

	// If the container originally started without DNS interception (e.g. plain allow_all)
	// and just switched to a domain-filtered policy, redirect its in-container DNS server to gwIP.
	if needDNSSwitch && gwIP != "" {
		cmd := fmt.Sprintf(`Get-NetAdapter | Set-DnsClientServerAddress -ServerAddresses '%s' -ErrorAction SilentlyContinue; ipconfig /flushdns | Out-Null`, gwIP)
		if _, err := c.Exec(ctx, ExecOptions{
			Command: cmd,
			Shell:   types.ShellPowerShell,
			Timeout: 15 * time.Second,
		}); err != nil {
			return fmt.Errorf("updated ACLs, but failed to point container DNS to %s: %w", gwIP, err)
		}
	}
	return nil
}

// Stats queries live HCS v2 compute system statistics (CPU, Memory, Storage) and HNS endpoint
// network counters for the running container.
func (c *hcsContainer) Stats(ctx context.Context) (*types.EnvStats, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	v2Sys := c.v2System
	uvmSys := c.uvmSystem
	nh := c.netHandle
	c.mu.Unlock()

	ctrProps, err := v2Sys.PropertiesQuery(&hcsv2.PropertyQuery{
		PropertyTypes: []string{"Statistics"},
	})
	if err != nil {
		return nil, fmt.Errorf("hcsv2 Statistics (%s): %w", c.id, err)
	}

	out := &types.EnvStats{
		EnvID:     c.id,
		Isolation: c.isolation,
		HCSState:  ctrProps.State,
		Timestamp: time.Now().UTC(),
	}

	stats := ctrProps.Statistics
	var vmMem *hcsv2.VMMemoryInfo
	if c.isolation == types.IsolationHyperV && uvmSys != nil {
		if uvmProps, uErr := uvmSys.PropertiesQuery(&hcsv2.PropertyQuery{
			PropertyTypes: []string{"Statistics", "Memory"},
		}); uErr == nil && uvmProps != nil {
			if out.HCSState == "" {
				out.HCSState = uvmProps.State
			} else if strings.EqualFold(uvmProps.State, "Paused") {
				out.HCSState = uvmProps.State
			}
			if stats == nil {
				stats = uvmProps.Statistics
			}
			if uvmProps.Memory != nil {
				vmMem = uvmProps.Memory.VirtualMachineMemory
			}
		}
	}

	if stats != nil {
		if !stats.Timestamp.IsZero() {
			out.Timestamp = stats.Timestamp.UTC()
		}
		if !stats.ContainerStartTime.IsZero() {
			t := stats.ContainerStartTime.UTC()
			out.ContainerStartTime = &t
		}
		out.UptimeMS = int64(stats.Uptime100ns / 10_000)
		if stats.Processor != nil {
			out.CPU = &types.EnvCPUStats{
				TotalRuntimeMS:  int64(stats.Processor.TotalRuntime100ns / 10_000),
				UserRuntimeMS:   int64(stats.Processor.RuntimeUser100ns / 10_000),
				KernelRuntimeMS: int64(stats.Processor.RuntimeKernel100ns / 10_000),
				Total100ns:      stats.Processor.TotalRuntime100ns,
			}
		}
		if stats.Memory != nil {
			out.Memory = &types.EnvMemoryStats{
				CommitBytes:            stats.Memory.MemoryUsageCommitBytes,
				CommitPeakBytes:        stats.Memory.MemoryUsageCommitPeakBytes,
				PrivateWorkingSetBytes: stats.Memory.MemoryUsagePrivateWorkingSetBytes,
			}
		}
		if stats.Storage != nil {
			out.Storage = &types.EnvStorageStats{
				ReadCount:  stats.Storage.ReadCountNormalized,
				ReadBytes:  stats.Storage.ReadSizeBytes,
				WriteCount: stats.Storage.WriteCountNormalized,
				WriteBytes: stats.Storage.WriteSizeBytes,
			}
		}
	}

	if vmMem != nil {
		if out.Memory == nil {
			out.Memory = &types.EnvMemoryStats{}
		}
		// HCS v2 VmMemory.AssignedMemory is reported in 4 KiB pages (256 pages = 1 MiB).
		out.Memory.VMAssignedMB = (vmMem.AssignedMemory * 4096) / (1024 * 1024)
		// MaxInt32 (2147483647) is HCS's sentinel when dynamic memory ballooning is disabled.
		if vmMem.AvailableMemory > 0 && vmMem.AvailableMemory < 0x7fffffff {
			out.Memory.VMAvailableMB = vmMem.AvailableMemory
		}
	}

	if nh != nil && nh.EndpointID != "" {
		if netStats, nErr := hcsshim.GetHNSEndpointStats(nh.EndpointID); nErr == nil && netStats != nil {
			out.Network = &types.EnvNetworkStats{
				EndpointID:             nh.EndpointID,
				BytesReceived:          netStats.BytesReceived,
				BytesSent:              netStats.BytesSent,
				PacketsReceived:        netStats.PacketsReceived,
				PacketsSent:            netStats.PacketsSent,
				DroppedPacketsIncoming: netStats.DroppedPacketsIncoming,
				DroppedPacketsOutgoing: netStats.DroppedPacketsOutgoing,
			}
		}
	}

	return out, nil
}

func (c *hcsContainer) Exec(ctx context.Context, opts ExecOptions) (*ExecOutput, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	v2Sys := c.v2System
	c.mu.Unlock()

	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir = `C:\`
	}

	normShell, err := types.NormalizeShell(opts.Shell)
	if err != nil {
		return nil, err
	}
	if opts.ReuseShell && opts.Stdin == "" && opts.User == "" && len(opts.Env) == 0 && supportsReusableShell(normShell) {
		if out, rErr := c.execViaReusableShell(ctx, normShell, workDir, opts); rErr == nil {
			return out, nil
		}
	}

	cmdLine, err := BuildCommandLine(normShell, opts.Command)
	if err != nil {
		return nil, err
	}

	return execHCSv2(ctx, v2Sys, cmdLine, workDir, opts)
}

func execHCSv2(ctx context.Context, sys *hcsv2.System, cmdLine, workDir string, opts ExecOptions) (*ExecOutput, error) {
	params := &hcsv2.ProcessParameters{
		CommandLine:      cmdLine,
		WorkingDirectory: workDir,
		Environment:      opts.Env,
		User:             opts.User,
		CreateStdInPipe:  opts.Stdin != "",
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	}

	start := time.Now()
	proc, err := sys.CreateProcess(params)
	if err != nil {
		return nil, fmt.Errorf("hcsv2 CreateProcess: %w", err)
	}
	defer func() {
		_ = proc.Close()
	}()

	stdinPipe, stdoutPipe, stderrPipe := proc.Stdio()
	if opts.Stdin != "" && stdinPipe != nil {
		go func() {
			_, _ = io.WriteString(stdinPipe, opts.Stdin)
			_ = proc.CloseStdin()
		}()
	}

	maxBytes := opts.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	stdoutBuf := newLimitedBuffer(maxBytes)
	stderrBuf := newLimitedBuffer(maxBytes)

	var pipeWG sync.WaitGroup
	if stdoutPipe != nil {
		pipeWG.Add(1)
		go func() {
			defer pipeWG.Done()
			_, _ = io.Copy(stdoutBuf, stdoutPipe)
			_ = stdoutPipe.Close()
		}()
	}
	if stderrPipe != nil {
		pipeWG.Add(1)
		go func() {
			defer pipeWG.Done()
			_, _ = io.Copy(stderrBuf, stderrPipe)
			_ = stderrPipe.Close()
		}()
	}

	exitCode, timedOut, err := waitProcessAndDrain(ctx, proc, &pipeWG, stdoutPipe, stderrPipe, opts.Timeout, nil)
	if err != nil {
		return nil, fmt.Errorf("hcsv2 Process.Wait: %w", err)
	}

	return &ExecOutput{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		ExitCode:   exitCode,
		TimedOut:   timedOut,
		Truncated:  stdoutBuf.Truncated() || stderrBuf.Truncated(),
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// MountDir dynamically binds a host directory into an active container environment with zero downtime:
//   - Process isolation (HCS v2): live Windows Bind Filter (BfSetupFilter).
//   - Hyper-V isolation (HCS v2): live UVM VSMB share + hosted Container/MappedDirectories Add.
func (c *hcsContainer) MountDir(ctx context.Context, spec types.MountSpec) error {
	absHost, err := filepath.Abs(strings.TrimSpace(spec.HostPath))
	if err != nil {
		return fmt.Errorf("resolve host_path %q: %w", spec.HostPath, err)
	}
	st, err := os.Stat(absHost)
	if err != nil {
		return fmt.Errorf("host_path %q: %w", absHost, err)
	}
	if !st.IsDir() {
		return fmt.Errorf("host_path %q must be a directory", absHost)
	}
	normContainer, err := NormalizeContainerFilePath(spec.ContainerPath)
	if err != nil {
		return fmt.Errorf("invalid container_path: %w", err)
	}
	normSpec := types.MountSpec{
		HostPath:      absHost,
		ContainerPath: normContainer,
		ReadOnly:      spec.ReadOnly,
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isDestroyedLocked() {
		return fmt.Errorf("container %s is already destroyed", c.id)
	}
	lowerTarget := strings.ToLower(normContainer)
	for _, existing := range c.mounts {
		if strings.EqualFold(strings.TrimRight(existing.ContainerPath, `\`), lowerTarget) {
			return fmt.Errorf("container_path %q is already mounted", normContainer)
		}
	}

	if c.isolation == types.IsolationProcess {
		virtRoot, ok := resolveVolumeHostPath(c.volumePath, normContainer)
		if !ok {
			return fmt.Errorf("dynamic bind mount in process isolation requires a C:\\ path (got %q)", normContainer)
		}
		if err := os.MkdirAll(virtRoot, 0o755); err != nil {
			return fmt.Errorf("create container mount point %q: %w", normContainer, err)
		}
		if err := hcsv2.SetupBindFilter(virtRoot, absHost, spec.ReadOnly); err != nil {
			_ = os.Remove(virtRoot)
			return err
		}
		c.dynamicBindRoots[lowerTarget] = virtRoot
		c.mounts = append(c.mounts, normSpec)
		return nil
	}

	// Hyper-V isolation (HCS v2): zero-downtime VSMB share + hosted Container/MappedDirectories Add.
	if c.uvmSystem == nil {
		return fmt.Errorf("hyperv container %s has no active UVM", c.id)
	}
	c.vsmbCounter++
	shareName := fmt.Sprintf("s%x", c.vsmbCounter)
	if err := addUVMVSMBShare(ctx, c.uvmSystem, shareName, absHost, spec.ReadOnly); err != nil {
		return fmt.Errorf("hyperv hot-mount AddVSMB(%s): %w", absHost, err)
	}
	guestPath := hcsv2.VSMBSharePrefix + shareName
	if err := modifySiloMappedDir(ctx, c.v2System, hcsv2.RequestTypeAdd, guestPath, normContainer, spec.ReadOnly); err != nil {
		_ = removeUVMVSMBShare(context.Background(), c.uvmSystem, shareName)
		return fmt.Errorf("hyperv hot-mount MappedDirectories Add(%s): %w", normContainer, err)
	}
	if c.vsmbMounts == nil {
		c.vsmbMounts = make(map[string]vsmbMountEntry)
	}
	c.vsmbMounts[lowerTarget] = vsmbMountEntry{
		shareName: shareName,
		guestPath: guestPath,
	}
	c.mounts = append(c.mounts, normSpec)
	return nil
}

// UnmountDir dynamically removes a mounted host directory from an active container environment.
func (c *hcsContainer) UnmountDir(ctx context.Context, containerPath string) error {
	normContainer, err := NormalizeContainerFilePath(containerPath)
	if err != nil {
		return fmt.Errorf("invalid container_path: %w", err)
	}
	lowerTarget := strings.ToLower(normContainer)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isDestroyedLocked() {
		return fmt.Errorf("container %s is already destroyed", c.id)
	}

	idx := -1
	for i, m := range c.mounts {
		if strings.EqualFold(strings.TrimRight(m.ContainerPath, `\`), lowerTarget) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("mount not found at container_path %q", normContainer)
	}

	updated := make([]types.MountSpec, 0, len(c.mounts)-1)
	updated = append(updated, c.mounts[:idx]...)
	updated = append(updated, c.mounts[idx+1:]...)

	if c.isolation == types.IsolationProcess {
		virtRoot, ok := c.dynamicBindRoots[lowerTarget]
		if !ok {
			if resolved, rOK := resolveVolumeHostPath(c.volumePath, normContainer); rOK {
				virtRoot = resolved
			}
		}
		if virtRoot == "" {
			return fmt.Errorf("cannot resolve volume mount path for %q", normContainer)
		}
		if err := hcsv2.RemoveBindFilter(virtRoot); err != nil {
			return err
		}
		delete(c.dynamicBindRoots, lowerTarget)
		_ = os.Remove(virtRoot)
		c.mounts = updated
		return nil
	}

	// Hyper-V isolation (HCS v2): zero-downtime MappedDirectories Remove + VSMB Remove.
	entry, ok := c.vsmbMounts[lowerTarget]
	if !ok {
		return fmt.Errorf("VSMB mount state not found for %q", normContainer)
	}
	if err := modifySiloMappedDir(ctx, c.v2System, hcsv2.RequestTypeRemove, entry.guestPath, normContainer, false); err != nil {
		return fmt.Errorf("hyperv hot-unmount MappedDirectories Remove(%s): %w", normContainer, err)
	}
	if c.uvmSystem != nil {
		_ = removeUVMVSMBShare(ctx, c.uvmSystem, entry.shareName)
	}
	delete(c.vsmbMounts, lowerTarget)
	c.mounts = updated
	return nil
}

type detachedContainerResources struct {
	v2Sys      *hcsv2.System
	uvmSys     *hcsv2.System
	dynRoots   map[string]string
	bgProcs    []*managedProcess
	portFwds   []*portForwardEntry
	fileHelper *persistentFileHelper
	shells     []*persistentShellSession
}

func (c *hcsContainer) detachForTeardownLocked() detachedContainerResources {
	c.destroyed = true
	res := detachedContainerResources{
		v2Sys:    c.v2System,
		uvmSys:   c.uvmSystem,
		dynRoots: c.dynamicBindRoots,
		bgProcs:  c.stopAllProcessesLocked(),
		portFwds: c.closeAllPortForwardsLocked(),
	}
	res.fileHelper, res.shells = c.detachPersistentHelpersLocked()
	c.v2System = nil
	c.uvmSystem = nil
	c.dynamicBindRoots = nil
	return res
}

func (d detachedContainerResources) stopAuxiliary() {
	d.fileHelper.close()
	for _, s := range d.shells {
		s.close()
	}
	for _, pf := range d.portFwds {
		pf.close()
	}
	for _, mp := range d.bgProcs {
		_ = mp.proc.Kill()
	}
}

func (c *hcsContainer) Destroy(ctx context.Context) error {
	c.mu.Lock()
	if c.destroyed {
		c.mu.Unlock()
		return nil
	}
	res := c.detachForTeardownLocked()
	c.mu.Unlock()

	res.stopAuxiliary()
	v2Sys, uvmSys, dynRoots := res.v2Sys, res.uvmSys, res.dynRoots

	var errs []error

	if v2Sys != nil {
		// Fast teardown: destroyed sandboxes do not preserve disk state (unlike ExportLayerTar),
		// so terminate immediately instead of waiting on graceful Windows OS shutdown.
		if err := v2Sys.Terminate(ctx, defaultTerminateWait); err != nil && !hcsv2.IsAlreadyStopped(err) {
			_ = v2Sys.Terminate(context.Background(), defaultTerminateWait)
		}
		if err := v2Sys.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close HCS v2 container: %w", err))
		}
	}

	if uvmSys != nil {
		if err := uvmSys.Terminate(context.Background(), defaultTerminateWait); err != nil && !hcsv2.IsAlreadyStopped(err) {
			errs = append(errs, fmt.Errorf("terminate HCS v2 UVM: %w", err))
		}
		if err := uvmSys.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close HCS v2 UVM: %w", err))
		}
	}

	// Remove any dynamic Bind Filter mounts before detaching/deactivating the scratch volume.
	for _, virtRoot := range dynRoots {
		_ = hcsv2.RemoveBindFilter(virtRoot)
	}

	if c.netHandle != nil {
		if err := c.netHandle.Release(); err != nil {
			errs = append(errs, fmt.Errorf("release HCN endpoint/DNS policy: %w", err))
		}
	}

	if c.isolation == types.IsolationProcess {
		if c.useCimFS {
			if c.volumePath != "" {
				if err := computestorage.DetachOverlayFilter(context.Background(), c.volumePath, "UnionFS"); err != nil {
					errs = append(errs, fmt.Errorf("detach UnionFS filter: %w", err))
				}
			}
			if err := hcsshim.DeactivateLayer(c.driverInfo, c.id); err != nil {
				errs = append(errs, fmt.Errorf("deactivate scratch layer: %w", err))
			}
			if err := c.releaseCim(); err != nil {
				errs = append(errs, fmt.Errorf("release shared CimFS volume: %w", err))
			}
		} else {
			if err := hcsshim.UnprepareLayer(c.driverInfo, c.id); err != nil {
				errs = append(errs, fmt.Errorf("unprepare scratch layer: %w", err))
			}
			if err := hcsshim.DeactivateLayer(c.driverInfo, c.id); err != nil {
				errs = append(errs, fmt.Errorf("deactivate scratch layer: %w", err))
			}
		}
	}

	if err := hcsshim.DestroyLayer(c.driverInfo, c.id); err != nil {
		errs = append(errs, fmt.Errorf("destroy scratch layer: %w", err))
	}
	if err := os.RemoveAll(c.scratchPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove scratch dir: %w", err))
	}

	return errors.Join(errs...)
}

// ExportLayerTar gracefully shuts down the container so Windows flushes Registry Hives,
// streams the writable scratch layer diff as an OCI/Win32-backup tar archive via Microsoft
// hcsshim's official ociwclayer.ExportLayerToTar, and cleans up the container scratch space.
func (c *hcsContainer) ExportLayerTar(ctx context.Context, w io.Writer) error {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return fmt.Errorf("container %s is already destroyed", c.id)
	}
	res := c.detachForTeardownLocked()
	c.mu.Unlock()

	res.stopAuxiliary()
	v2Sys, uvmSys, dynRoots := res.v2Sys, res.uvmSys, res.dynRoots

	layerActivated := c.isolation == types.IsolationProcess
	defer func() {
		for _, virtRoot := range dynRoots {
			_ = hcsv2.RemoveBindFilter(virtRoot)
		}
		if c.netHandle != nil {
			_ = c.netHandle.Release()
		}
		if layerActivated {
			_ = hcsshim.DeactivateLayer(c.driverInfo, c.id)
		}
		_ = c.releaseCim()
		_ = hcsshim.DestroyLayer(c.driverInfo, c.id)
		_ = os.RemoveAll(c.scratchPath)
	}()

	// Step 1: Graceful shutdown of hosted/process container so Registry Hives flush cleanly.
	if v2Sys != nil {
		if err := v2Sys.Shutdown(ctx, 30*time.Second); err != nil && !hcsv2.IsAlreadyStopped(err) {
			_ = v2Sys.Terminate(context.Background(), defaultTerminateWait)
		}
		if err := v2Sys.Close(); err != nil {
			return fmt.Errorf("close HCS v2 container before export: %w", err)
		}
	}

	// For Hyper-V mode, detach combined layers + terminate UVM so sandbox.vhdx is unlocked cleanly.
	if uvmSys != nil {
		if c.guestScratchPath != "" {
			_ = uvmSys.Modify(context.Background(), &hcsv2.ModifySettingRequest{
				GuestRequest: hcsv2.GuestModificationRequest{
					RequestType:  hcsv2.RequestTypeRemove,
					ResourceType: hcsv2.GuestResourceCombinedLayers,
					Settings: hcsv2.WCOWCombinedLayers{
						ContainerRootPath: c.guestScratchPath,
					},
				},
			})
			_ = uvmSys.Modify(context.Background(), &hcsv2.ModifySettingRequest{
				GuestRequest: hcsv2.GuestModificationRequest{
					RequestType:  hcsv2.RequestTypeRemove,
					ResourceType: hcsv2.GuestResourceMappedVirtualDisk,
					Settings: hcsv2.WCOWMappedVirtualDisk{
						ContainerPath: c.guestScratchPath,
						Lun:           1,
					},
				},
			})
		}
		_ = uvmSys.Terminate(context.Background(), defaultTerminateWait)
		if err := uvmSys.Close(); err != nil {
			return fmt.Errorf("close HCS v2 UVM before export: %w", err)
		}
		_ = os.RemoveAll(filepath.Join(c.scratchPath, "vm"))
	}

	// Step 2: ociwclayer.ExportLayerToTar activates, prepares, unprepares, and exports the
	// scratch VHDX itself, so detach and deactivate first if currently mounted on the host.
	if c.isolation == types.IsolationProcess {
		if c.useCimFS {
			if c.volumePath != "" {
				if err := computestorage.DetachOverlayFilter(context.Background(), c.volumePath, "UnionFS"); err != nil {
					return fmt.Errorf("detach UnionFS filter before export: %w", err)
				}
			}
		} else {
			if err := hcsshim.UnprepareLayer(c.driverInfo, c.id); err != nil {
				return fmt.Errorf("unprepare scratch layer before export: %w", err)
			}
		}
		if err := hcsshim.DeactivateLayer(c.driverInfo, c.id); err != nil {
			return fmt.Errorf("deactivate scratch layer before export: %w", err)
		}
		layerActivated = false
	}

	// Step 3: Acquire backup/restore privileges and stream OCI tar via official hcsshim API.
	if err := winio.EnableProcessPrivileges([]string{
		winio.SeBackupPrivilege,
		winio.SeRestorePrivilege,
		winio.SeSecurityPrivilege,
	}); err != nil {
		return fmt.Errorf("enable backup/restore privileges for layer export: %w", err)
	}

	if err := ociwclayer.ExportLayerToTar(ctx, w, c.scratchPath, c.parentLayers); err != nil {
		return fmt.Errorf("ociwclayer ExportLayerToTar (%s): %w", c.id, err)
	}
	return nil
}
