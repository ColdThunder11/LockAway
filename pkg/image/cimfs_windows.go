//go:build windows

package image

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"github.com/Microsoft/hcsshim/pkg/ociwclayer"
	"github.com/Microsoft/hcsshim/pkg/ociwclayer/cim"

	"github.com/coldthunder11/lockaway/pkg/types"
)

const cimReadyMarkerFile = ".lockaway-cim-ready"

// IsCimFSSupported reports whether the host Windows OS supports CimFS read-only image layers.
func IsCimFSSupported() bool {
	return cimfs.IsCimFSSupported()
}

// CimLayersDir returns the shared directory storing all forked CimFS .cim/region/objectID files.
// Per Windows CimFS rules, forked child CIMs must reside in the same directory as their parent CIMs.
func (s *Store) CimLayersDir() string {
	return filepath.Join(s.rootDir, "cimlayers")
}

// CimMetaDir returns the directory storing per-layer CimFS extraction metadata (Hives, layout).
func (s *Store) CimMetaDir() string {
	return filepath.Join(s.rootDir, "cimmeta")
}

func isCimLayerReady(cimPath, metaDir string) bool {
	if _, err := os.Stat(cimPath); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(metaDir, cimReadyMarkerFile)); err != nil {
		return false
	}
	return true
}

func markCimLayerReady(metaDir string) error {
	return os.WriteFile(filepath.Join(metaDir, cimReadyMarkerFile), []byte("ok\n"), 0o644)
}

func (s *Store) cleanupCimLayer(ctx context.Context, cimPath, metaDir string) {
	if _, err := os.Stat(cimPath); err == nil {
		_ = cimfs.DestroyCim(ctx, cimPath)
	}
	cleanStaleCimTempFiles(s.CimLayersDir())
	_ = os.RemoveAll(metaDir)
}

// cleanStaleCimTempFiles removes leftover cim-*.tmp staging files created by
// Windows cimfs.dll when a previous CIM write aborted mid-stream. If left behind,
// cimfs.dll fails subsequent CimCreateFile calls with ERROR_FILE_EXISTS.
func cleanStaleCimTempFiles(cimDir string) {
	entries, err := os.ReadDir(cimDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if strings.HasPrefix(name, "cim-") && strings.HasSuffix(name, ".tmp") {
			_ = os.Remove(filepath.Join(cimDir, e.Name()))
		}
	}
}

// EnsureImageCim ensures that an upstream OCI image has Forked CimFS layers on disk.
func (s *Store) EnsureImageCim(ctx context.Context, img *types.ImageInfo, progress ProgressFunc) (*types.ImageInfo, error) {
	if !cimfs.IsCimFSSupported() {
		return nil, fmt.Errorf("CimFS is not supported on this Windows host")
	}
	if img == nil {
		return nil, fmt.Errorf("image cannot be nil")
	}
	if img.CimPath != "" && len(img.CimMetaPaths) > 0 && isCimLayerReady(img.CimPath, img.CimMetaPaths[0]) {
		return img, nil
	}
	if img.BaseImage == "" {
		return s.Pull(ctx, img.Reference, false, progress)
	}
	return nil, fmt.Errorf("derived image %q was baked without CimFS (re-bake from base image with --force)", img.Reference)
}

// ImportBakedLayerFromTar imports a baked diff layer from an official ociwclayer.ExportLayerToTar
// stream into wcifs (for Hyper-V/fallback) and optionally Forked CimFS (for HCS v2 Process+UnionFS)
// in a single streaming pass using the exact same dual-import pipeline as Pull.
func (s *Store) ImportBakedLayerFromTar(ctx context.Context, r io.Reader, newLayerID string, baseImg *types.ImageInfo, wantCim bool) (wcifsLayerPath, cimPath, cimMetaDir string, sizeBytes int64, err error) {
	if err := enableLayerPrivileges(); err != nil {
		return "", "", "", 0, fmt.Errorf("enable backup/restore privileges: %w", err)
	}

	wcifsLayerPath = filepath.Join(s.layersDir, newLayerID)
	if _, statErr := os.Stat(wcifsLayerPath); statErr == nil {
		_ = destroyLayerPath(s.layersDir, newLayerID)
	}

	var cimParentsTopDown, cimMetasTopDown []string
	if wantCim && IsCimFSSupported() && baseImg.CimPath != "" && len(baseImg.CimMetaPaths) > 0 {
		if err := os.MkdirAll(s.CimLayersDir(), 0o755); err != nil {
			return "", "", "", 0, fmt.Errorf("create cimlayers dir: %w", err)
		}
		if err := os.MkdirAll(s.CimMetaDir(), 0o755); err != nil {
			return "", "", "", 0, fmt.Errorf("create cimmeta dir: %w", err)
		}
		cimPath = filepath.Join(s.CimLayersDir(), newLayerID+".cim")
		cimMetaDir = filepath.Join(s.CimMetaDir(), newLayerID)
		s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
		cimParentsTopDown = []string{baseImg.CimPath}
		cimMetasTopDown = baseImg.CimMetaPaths
	} else {
		wantCim = false
	}

	n, importErr := importLayerDual(ctx, r, true, wcifsLayerPath, baseImg.LayerPaths, wantCim, cimMetaDir, cimPath, cimMetasTopDown, cimParentsTopDown)
	if importErr != nil {
		_ = destroyLayerPath(s.layersDir, newLayerID)
		if wantCim {
			s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
		}
		return "", "", "", 0, importErr
	}

	if err := markLayerReady(wcifsLayerPath); err != nil {
		_ = destroyLayerPath(s.layersDir, newLayerID)
		if wantCim {
			s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
		}
		return "", "", "", 0, err
	}
	if wantCim {
		if err := markCimLayerReady(cimMetaDir); err != nil {
			s.cleanupCimLayer(ctx, cimPath, cimMetaDir)
			return "", "", "", 0, err
		}
	}
	return wcifsLayerPath, cimPath, cimMetaDir, n, nil
}

// importLayerDual streams a single OCI tar reader into wcifs and/or Forked CimFS in one pass.
func importLayerDual(ctx context.Context, r io.Reader, wantWCIFS bool, wcifsPath string, wcifsParentsTopDown []string, wantCim bool, cimMetaDir, cimPath string, cimMetaParentsTopDown, cimParentsTopDown []string) (int64, error) {
	if wantWCIFS && !wantCim {
		return ociwclayer.ImportLayerFromTar(ctx, r, wcifsPath, wcifsParentsTopDown)
	}
	if !wantWCIFS && wantCim {
		return cim.ImportCimLayerFromTar(ctx, r, cimMetaDir, cimPath, cimMetaParentsTopDown, cimParentsTopDown)
	}

	pr, pw := io.Pipe()
	cimErrCh := make(chan error, 1)
	go func() {
		_, err := cim.ImportCimLayerFromTar(ctx, pr, cimMetaDir, cimPath, cimMetaParentsTopDown, cimParentsTopDown)
		_ = pr.CloseWithError(err)
		cimErrCh <- err
	}()

	tr := io.TeeReader(r, pw)
	n, wcifsErr := ociwclayer.ImportLayerFromTar(ctx, tr, wcifsPath, wcifsParentsTopDown)
	if wcifsErr != nil {
		_ = pw.CloseWithError(wcifsErr)
		<-cimErrCh
		return 0, wcifsErr
	}
	_, _ = io.Copy(io.Discard, tr)
	_ = pw.Close()

	if cimErr := <-cimErrCh; cimErr != nil {
		return n, fmt.Errorf("cimfs import: %w", cimErr)
	}
	return n, nil
}

// pruneUnusedCimLayers removes orphaned .cim files and cimmeta directories not referenced
// by any registered image in the local store.
func (s *Store) pruneUnusedCimLayers(ctx context.Context, usedIDs map[string]bool) int {
	pruned := 0
	cleanStaleCimTempFiles(s.CimLayersDir())
	if entries, err := os.ReadDir(s.CimLayersDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".cim") {
				continue
			}
			id := strings.ToLower(strings.TrimSuffix(e.Name(), ".cim"))
			if usedIDs[id] {
				continue
			}
			if err := cimfs.DestroyCim(ctx, filepath.Join(s.CimLayersDir(), e.Name())); err == nil {
				pruned++
			}
		}
	}
	if entries, err := os.ReadDir(s.CimMetaDir()); err == nil {
		for _, e := range entries {
			if !e.IsDir() || usedIDs[strings.ToLower(e.Name())] {
				continue
			}
			if err := os.RemoveAll(filepath.Join(s.CimMetaDir(), e.Name())); err == nil {
				pruned++
			}
		}
	}
	return pruned
}
