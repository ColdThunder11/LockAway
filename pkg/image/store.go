//go:build windows

package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	winio "github.com/Microsoft/go-winio"
	"github.com/Microsoft/hcsshim"
	"github.com/Microsoft/hcsshim/osversion"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/coldthunder11/lockaway/pkg/types"
)

const readyMarkerFile = ".lockaway-layer-ready"

// ProgressFunc receives optional progress updates during image pulls.
type ProgressFunc func(stage string, detail string)

// Store manages Windows OCI images and unpacked wcifs layers in a local directory.
// It talks directly to OCI registries (such as mcr.microsoft.com) and unpacks
// layers via Microsoft's ociwclayer/wclayer APIs without requiring Docker.
type Store struct {
	rootDir   string
	layersDir string
	imagesDir string
	transport http.RoundTripper
	hostBuild uint16

	mu        sync.Mutex
	pullLocks map[string]*sync.Mutex
}

// StoreOption configures a Store instance.
type StoreOption func(*Store)

// WithTransport sets a custom HTTP RoundTripper for registry calls.
func WithTransport(rt http.RoundTripper) StoreOption {
	return func(s *Store) {
		if rt != nil {
			s.transport = rt
		}
	}
}

// WithHostBuild overrides the detected Windows build number (useful for testing).
func WithHostBuild(build uint16) StoreOption {
	return func(s *Store) {
		s.hostBuild = build
	}
}

// NewStore creates or opens an image store rooted at rootDir (e.g., ./.lockaway).
func NewStore(rootDir string, opts ...StoreOption) (*Store, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve store root %q: %w", rootDir, err)
	}

	s := &Store{
		rootDir:   absRoot,
		layersDir: filepath.Join(absRoot, "layers"),
		imagesDir: filepath.Join(absRoot, "images"),
		transport: defaultWindowsTransport(),
		hostBuild: osversion.Build(),
		pullLocks: make(map[string]*sync.Mutex),
	}
	for _, opt := range opts {
		opt(s)
	}

	if err := os.MkdirAll(s.layersDir, 0o755); err != nil {
		return nil, fmt.Errorf("create layers dir: %w", err)
	}
	if err := os.MkdirAll(s.imagesDir, 0o755); err != nil {
		return nil, fmt.Errorf("create images dir: %w", err)
	}
	return s, nil
}

// RootDir returns the absolute root directory of the store.
func (s *Store) RootDir() string {
	return s.rootDir
}

// DefaultTransport returns the store's HTTP transport (respecting env and Windows system proxy).
func (s *Store) DefaultTransport() http.RoundTripper {
	if s.transport != nil {
		return s.transport
	}
	return defaultWindowsTransport()
}

// RegisterDerivedImage registers a newly committed read-only HCS layer on top of base
// as a reusable local image (usable in both Process and Hyper-V isolation).
func (s *Store) RegisterDerivedImage(reference string, base *types.ImageInfo, newLayerPath string, addedTools []string) (*types.ImageInfo, error) {
	return s.RegisterDerivedImageWithCim(reference, base, newLayerPath, "", nil, addedTools)
}

// RegisterDerivedImageWithCim registers a newly committed read-only HCS layer along with an
// optional Forked CimFS .cim image path for accelerated HCS v2 UnionFS mounts.
func (s *Store) RegisterDerivedImageWithCim(reference string, base *types.ImageInfo, newLayerPath, cimPath string, cimMetaPathsTopDown []string, addedTools []string) (*types.ImageInfo, error) {
	if base == nil || len(base.LayerPaths) == 0 {
		return nil, errors.New("base image cannot be empty")
	}
	normRef, err := normalizeReference(reference)
	if err != nil {
		return nil, err
	}
	if err := markLayerReady(newLayerPath); err != nil {
		return nil, fmt.Errorf("mark derived layer ready: %w", err)
	}

	layersTopDown := make([]string, 0, len(base.LayerPaths)+1)
	layersTopDown = append(layersTopDown, newLayerPath)
	layersTopDown = append(layersTopDown, base.LayerPaths...)

	uvmPath := findUtilityVMPath(layersTopDown)
	if uvmPath == "" {
		uvmPath = base.UtilityVMPath
	}

	allTools := make([]string, 0, len(base.Tools)+len(addedTools))
	allTools = append(allTools, base.Tools...)
	allTools = append(allTools, addedTools...)

	layerFormat := "wcifs"
	if cimPath != "" {
		layerFormat = "cimfs"
	}

	sum := sha256.Sum256([]byte(base.Digest + "|" + filepath.Base(newLayerPath) + "|" + cimPath + "|" + strings.Join(allTools, ",")))
	info := &types.ImageInfo{
		Reference:     normRef,
		Digest:        "sha256:" + hex.EncodeToString(sum[:]),
		BaseImage:     base.Reference,
		Tools:         allTools,
		OSVersion:     base.OSVersion,
		Architecture:  base.Architecture,
		LayerFormat:   layerFormat,
		LayerPaths:    layersTopDown,
		CimPath:       cimPath,
		CimMetaPaths:  append([]string(nil), cimMetaPathsTopDown...),
		UtilityVMPath: uvmPath,
		SizeBytes:     base.SizeBytes + dirSizeBytes(newLayerPath),
		PulledAt:      time.Now().UTC(),
	}

	if err := writeImageMetadata(s.imageMetadataPath(normRef), info); err != nil {
		return nil, fmt.Errorf("write derived image metadata: %w", err)
	}
	return info, nil
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, statErr := d.Info(); statErr == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

// LayersDir returns the directory holding unpacked Windows container layers.
func (s *Store) LayersDir() string {
	return s.layersDir
}

// List returns metadata for all locally unpacked images.
func (s *Store) List() ([]types.ImageInfo, error) {
	entries, err := os.ReadDir(s.imagesDir)
	if err != nil {
		return nil, fmt.Errorf("read images dir: %w", err)
	}
	result := make([]types.ImageInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := readImageMetadata(filepath.Join(s.imagesDir, entry.Name()))
		if err != nil {
			continue
		}
		result = append(result, *info)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Reference < result[j].Reference
	})
	return result, nil
}

// PruneUnusedLayers destroys any wcifs/CimFS layers not referenced by any registered image.
func (s *Store) PruneUnusedLayers() (int, error) {
	imgs, err := s.List()
	if err != nil {
		return 0, err
	}
	used := make(map[string]bool)
	for _, img := range imgs {
		for _, lp := range img.LayerPaths {
			used[strings.ToLower(filepath.Base(lp))] = true
		}
		for _, mp := range img.CimMetaPaths {
			used[strings.ToLower(filepath.Base(mp))] = true
		}
		if img.CimPath != "" {
			used[strings.ToLower(strings.TrimSuffix(filepath.Base(img.CimPath), ".cim"))] = true
		}
	}

	entries, err := os.ReadDir(s.layersDir)
	if err != nil {
		return 0, fmt.Errorf("read layers dir: %w", err)
	}
	pruned := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if used[strings.ToLower(e.Name())] {
			continue
		}
		if err := destroyLayerPath(s.layersDir, e.Name()); err == nil {
			pruned++
		}
	}
	pruned += s.pruneUnusedCimLayers(context.Background(), used)
	return pruned, nil
}

// Get returns metadata for an already-pulled image if all of its layers are present on disk.
func (s *Store) Get(reference string) (*types.ImageInfo, error) {
	normRef, err := normalizeReference(reference)
	if err != nil {
		return nil, err
	}
	metaPath := s.imageMetadataPath(normRef)
	info, err := readImageMetadata(metaPath)
	if err != nil {
		return nil, err
	}
	if err := s.verifyLayersReady(info.LayerPaths); err != nil {
		return nil, fmt.Errorf("image %q layers incomplete: %w", normRef, err)
	}
	return info, nil
}

// Ensure returns a locally cached image or pulls and unpacks it from the registry.
func (s *Store) Ensure(ctx context.Context, reference string, progress ProgressFunc) (*types.ImageInfo, error) {
	if info, err := s.Get(reference); err == nil {
		return info, nil
	}
	return s.Pull(ctx, reference, false, progress)
}

// Pull downloads a Windows OCI image and imports its layers via Windows HCS/wclayer.
func (s *Store) Pull(ctx context.Context, reference string, force bool, progress ProgressFunc) (*types.ImageInfo, error) {
	normRef, err := normalizeReference(reference)
	if err != nil {
		return nil, err
	}

	lock := s.getPullLock(normRef)
	lock.Lock()
	defer lock.Unlock()

	if !force {
		if info, err := s.Get(normRef); err == nil {
			cimOK := !IsCimFSSupported() || (info.CimPath != "" && len(info.CimMetaPaths) > 0 && isCimLayerReady(info.CimPath, info.CimMetaPaths[0]))
			if cimOK {
				emitProgress(progress, "cached", fmt.Sprintf("image %s already unpacked", normRef))
				return info, nil
			}
		}
	}

	if err := enableLayerPrivileges(); err != nil {
		return nil, fmt.Errorf("enable backup/restore privileges (run as Administrator): %w", err)
	}

	ref, err := name.ParseReference(normRef)
	if err != nil {
		return nil, fmt.Errorf("parse image reference %q: %w", normRef, err)
	}

	remoteOpts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
	}
	if s.transport != nil {
		remoteOpts = append(remoteOpts, remote.WithTransport(s.transport))
	}

	emitProgress(progress, "manifest", fmt.Sprintf("fetching manifest for %s", normRef))
	desc, err := remote.Get(ref, remoteOpts...)
	if err != nil {
		return nil, fmt.Errorf("fetch registry descriptor for %s: %w", normRef, err)
	}

	img, selectedOSVer, err := s.resolveWindowsImage(desc)
	if err != nil {
		return nil, fmt.Errorf("resolve Windows image for %s: %w", normRef, err)
	}

	digest, err := img.Digest()
	if err != nil {
		return nil, fmt.Errorf("read image digest: %w", err)
	}
	cfgFile, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read image config: %w", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, fmt.Errorf("read image layers: %w", err)
	}
	if len(layers) == 0 {
		return nil, fmt.Errorf("image %s contains zero layers", normRef)
	}

	// OCI manifest layers are ordered base (index 0) -> top (index N-1).
	// Windows HCS / wclayer parentLayerPaths must be ordered top -> base.
	var importedBottomUp []string
	var cimPathsBottomUp []string
	var cimMetasBottomUp []string
	var totalBytes int64
	chainHash := ""

	enableCimFS := IsCimFSSupported()
	if enableCimFS {
		_ = os.MkdirAll(s.CimLayersDir(), 0o755)
		_ = os.MkdirAll(s.CimMetaDir(), 0o755)
	}

	for idx, layer := range layers {
		diffID, err := layer.DiffID()
		if err != nil {
			return nil, fmt.Errorf("layer %d diffID: %w", idx, err)
		}
		chainHash = computeChainID(chainHash, diffID.String())
		layerDirName := chainHash
		layerPath := filepath.Join(s.layersDir, layerDirName)
		cimPath := filepath.Join(s.CimLayersDir(), layerDirName+".cim")
		cimMetaDir := filepath.Join(s.CimMetaDir(), layerDirName)

		parentPathsTopDown := reverseStrings(importedBottomUp)
		cimParentsTopDown := reverseStrings(cimPathsBottomUp)
		cimMetasTopDown := reverseStrings(cimMetasBottomUp)

		wcifsCached := !force && isLayerReady(layerPath)
		cimCached := !enableCimFS || (!force && isCimLayerReady(cimPath, cimMetaDir))

		if wcifsCached && cimCached {
			emitProgress(progress, "layer-cached", fmt.Sprintf("layer %d/%d (%s) already unpacked", idx+1, len(layers), layerDirName[:12]))
			importedBottomUp = append(importedBottomUp, layerPath)
			if enableCimFS {
				cimPathsBottomUp = append(cimPathsBottomUp, cimPath)
				cimMetasBottomUp = append(cimMetasBottomUp, cimMetaDir)
			}
			continue
		}

		wantWCIFS := !wcifsCached
		wantCim := enableCimFS && !cimCached

		if wantWCIFS {
			if _, statErr := os.Stat(layerPath); statErr == nil {
				_ = destroyLayerPath(s.layersDir, layerDirName)
			}
		}
		if wantCim {
			s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
		}

		modeLabel := "wcifs"
		if wantWCIFS && wantCim {
			modeLabel = "wcifs+cimfs"
		} else if wantCim {
			modeLabel = "cimfs"
		}
		emitProgress(progress, "layer-pull", fmt.Sprintf("downloading & importing layer %d/%d (%s, %s)", idx+1, len(layers), layerDirName[:12], modeLabel))
		rc, err := layer.Uncompressed()
		if err != nil {
			return nil, fmt.Errorf("open uncompressed stream for layer %d (%s): %w", idx, diffID, err)
		}

		n, importErr := importLayerDual(ctx, rc, wantWCIFS, layerPath, parentPathsTopDown, wantCim, cimMetaDir, cimPath, cimMetasTopDown, cimParentsTopDown)
		closeErr := rc.Close()
		if importErr != nil {
			if wantWCIFS {
				_ = destroyLayerPath(s.layersDir, layerDirName)
			}
			if wantCim {
				s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
			}
			return nil, fmt.Errorf("import Windows layer %d (%s): %w", idx, diffID, importErr)
		}
		if closeErr != nil && !errors.Is(closeErr, io.EOF) {
			if wantWCIFS {
				_ = destroyLayerPath(s.layersDir, layerDirName)
			}
			if wantCim {
				s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
			}
			return nil, fmt.Errorf("close layer %d stream: %w", idx, closeErr)
		}

		if wantWCIFS {
			if err := markLayerReady(layerPath); err != nil {
				return nil, fmt.Errorf("mark layer %s ready: %w", layerDirName, err)
			}
		}
		if wantCim {
			if err := markCimLayerReady(cimMetaDir); err != nil {
				return nil, fmt.Errorf("mark cim layer %s ready: %w", layerDirName, err)
			}
		}

		totalBytes += n
		importedBottomUp = append(importedBottomUp, layerPath)
		if enableCimFS {
			cimPathsBottomUp = append(cimPathsBottomUp, cimPath)
			cimMetasBottomUp = append(cimMetasBottomUp, cimMetaDir)
		}
		emitProgress(progress, "layer-done", fmt.Sprintf("layer %d/%d imported (%.1f MiB)", idx+1, len(layers), float64(n)/(1024*1024)))
	}

	// Reverse to top-to-bottom order as expected by HCS ContainerConfig.Layers and CreateScratchLayer.
	layersTopDown := reverseStrings(importedBottomUp)
	cimMetasTopDown := reverseStrings(cimMetasBottomUp)
	topCimPath := ""
	layerFormat := "wcifs"
	if enableCimFS && len(cimPathsBottomUp) > 0 {
		topCimPath = cimPathsBottomUp[len(cimPathsBottomUp)-1]
		layerFormat = "cimfs"
	}
	uvmPath := findUtilityVMPath(layersTopDown)

	osVer := selectedOSVer
	if osVer == "" && cfgFile != nil {
		osVer = cfgFile.OSVersion
	}
	arch := "amd64"
	if cfgFile != nil && cfgFile.Architecture != "" {
		arch = cfgFile.Architecture
	}

	info := &types.ImageInfo{
		Reference:     normRef,
		Digest:        digest.String(),
		OSVersion:     osVer,
		Architecture:  arch,
		LayerFormat:   layerFormat,
		LayerPaths:    layersTopDown,
		CimPath:       topCimPath,
		CimMetaPaths:  cimMetasTopDown,
		UtilityVMPath: uvmPath,
		SizeBytes:     totalBytes,
		PulledAt:      time.Now().UTC(),
	}

	if err := writeImageMetadata(s.imageMetadataPath(normRef), info); err != nil {
		return nil, fmt.Errorf("write image metadata: %w", err)
	}
	emitProgress(progress, "ready", fmt.Sprintf("image %s ready (%d layers, uvm=%v)", normRef, len(layersTopDown), uvmPath != ""))
	return info, nil
}

func (s *Store) resolveWindowsImage(desc *remote.Descriptor) (v1.Image, string, error) {
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return nil, "", fmt.Errorf("read image index: %w", err)
		}
		manifest, err := idx.IndexManifest()
		if err != nil {
			return nil, "", fmt.Errorf("read index manifest: %w", err)
		}
		chosen, err := selectBestWindowsManifest(manifest.Manifests, s.hostBuild)
		if err != nil {
			return nil, "", err
		}
		img, err := idx.Image(chosen.Digest)
		if err != nil {
			return nil, "", fmt.Errorf("fetch selected manifest %s: %w", chosen.Digest, err)
		}
		osVer := ""
		if chosen.Platform != nil {
			osVer = chosen.Platform.OSVersion
		}
		return img, osVer, nil
	}

	img, err := desc.Image()
	if err != nil {
		return nil, "", fmt.Errorf("read single image: %w", err)
	}
	return img, "", nil
}

// selectBestWindowsManifest selects the best windows/amd64 manifest matching hostBuild.
// Preference order:
//  1. Exact Windows build match (supports both Process and Hyper-V isolation).
//  2. Highest compatible Windows build <= hostBuild (supports Hyper-V isolation).
//  3. First windows/amd64 manifest if OSVersion is unspecified.
func selectBestWindowsManifest(manifests []v1.Descriptor, hostBuild uint16) (v1.Descriptor, error) {
	type candidate struct {
		desc  v1.Descriptor
		build uint16
	}
	var exact []candidate
	var lowerOrEqual []candidate
	var fallback []candidate

	for _, m := range manifests {
		if m.Platform == nil {
			continue
		}
		if !strings.EqualFold(m.Platform.OS, "windows") {
			continue
		}
		if m.Platform.Architecture != "" && !strings.EqualFold(m.Platform.Architecture, "amd64") {
			continue
		}
		b, ok := parseWindowsBuild(m.Platform.OSVersion)
		if !ok {
			fallback = append(fallback, candidate{desc: m})
			continue
		}
		if hostBuild > 0 && b == hostBuild {
			exact = append(exact, candidate{desc: m, build: b})
		} else if hostBuild == 0 || b < hostBuild {
			lowerOrEqual = append(lowerOrEqual, candidate{desc: m, build: b})
		} else {
			fallback = append(fallback, candidate{desc: m, build: b})
		}
	}

	if len(exact) > 0 {
		return exact[0].desc, nil
	}
	if len(lowerOrEqual) > 0 {
		sort.Slice(lowerOrEqual, func(i, j int) bool {
			return lowerOrEqual[i].build > lowerOrEqual[j].build
		})
		return lowerOrEqual[0].desc, nil
	}
	if len(fallback) > 0 {
		return fallback[0].desc, nil
	}
	return v1.Descriptor{}, fmt.Errorf("no compatible windows/amd64 manifest found for host build %d", hostBuild)
}

func parseWindowsBuild(osVersion string) (uint16, bool) {
	parts := strings.Split(strings.TrimSpace(osVersion), ".")
	if len(parts) < 3 {
		return 0, false
	}
	v, err := strconv.ParseUint(parts[2], 10, 16)
	if err != nil {
		return 0, false
	}
	return uint16(v), true
}

func enableLayerPrivileges() error {
	return winio.EnableProcessPrivileges([]string{
		winio.SeBackupPrivilege,
		winio.SeRestorePrivilege,
		winio.SeSecurityPrivilege,
	})
}

func (s *Store) getPullLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.pullLocks[key]; ok {
		return m
	}
	m := &sync.Mutex{}
	s.pullLocks[key] = m
	return m
}

func (s *Store) imageMetadataPath(normRef string) string {
	sum := sha256.Sum256([]byte(normRef))
	return filepath.Join(s.imagesDir, hex.EncodeToString(sum[:16])+".json")
}

func (s *Store) verifyLayersReady(layerPaths []string) error {
	if len(layerPaths) == 0 {
		return errors.New("empty layer list")
	}
	for _, p := range layerPaths {
		if !isLayerReady(p) {
			return fmt.Errorf("missing ready layer %s", p)
		}
	}
	return nil
}

func isLayerReady(layerPath string) bool {
	if _, err := os.Stat(filepath.Join(layerPath, readyMarkerFile)); err != nil {
		return false
	}
	parentDir := filepath.Dir(layerPath)
	layerID := filepath.Base(layerPath)
	exists, err := hcsshim.LayerExists(hcsshim.DriverInfo{Flavour: 1, HomeDir: parentDir}, layerID)
	if err == nil && exists {
		return true
	}
	// Fallback to Files directory presence if HCS query is unavailable in non-elevated unit checks.
	if _, statErr := os.Stat(filepath.Join(layerPath, "Files")); statErr == nil {
		return true
	}
	return false
}

func markLayerReady(layerPath string) error {
	return os.WriteFile(filepath.Join(layerPath, readyMarkerFile), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
}

func destroyLayerPath(homeDir, layerID string) error {
	info := hcsshim.DriverInfo{Flavour: 1, HomeDir: homeDir}
	_ = hcsshim.DestroyLayer(info, layerID)
	return os.RemoveAll(filepath.Join(homeDir, layerID))
}

func findUtilityVMPath(layersTopDown []string) string {
	for _, lp := range layersTopDown {
		candidate := filepath.Join(lp, "UtilityVM")
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			return candidate
		}
	}
	return ""
}

func computeChainID(parentChain, diffID string) string {
	if parentChain == "" {
		sum := sha256.Sum256([]byte(diffID))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(parentChain + " " + diffID))
	return hex.EncodeToString(sum[:])
}

func reverseStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

func normalizeReference(ref string) (string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		trimmed = types.DefaultImage
	}
	parsed, err := name.ParseReference(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid image reference %q: %w", trimmed, err)
	}
	return parsed.Name(), nil
}

func writeImageMetadata(path string, info *types.ImageInfo) error {
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readImageMetadata(path string) (*types.ImageInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var info types.ImageInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func emitProgress(fn ProgressFunc, stage, detail string) {
	if fn != nil {
		fn(stage, detail)
	}
}
