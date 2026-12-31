//go:build windows

package toolchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/coldthunder11/lockaway/pkg/image"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

// Baker provisions dev tools (python, node, dotnet, git, go, and optional custom scripts)
// inside a temporary Windows HCS container and commits the resulting scratch layer as a
// permanent, reusable read-only Windows container image.
type Baker struct {
	store    *image.Store
	rt       runtime.Runtime
	cache    *DownloadCache
	progress ProgressFunc
}

// NewBaker constructs a native HCS image baker backed by store and rt.
func NewBaker(store *image.Store, rt runtime.Runtime, progress ProgressFunc) (*Baker, error) {
	if store == nil {
		return nil, errors.New("image store cannot be nil")
	}
	if rt == nil {
		return nil, errors.New("runtime cannot be nil")
	}
	cache, err := NewDownloadCache(store.RootDir(), store.DefaultTransport())
	if err != nil {
		return nil, err
	}
	return &Baker{
		store:    store,
		rt:       rt,
		cache:    cache,
		progress: progress,
	}, nil
}

// ListTools returns metadata for all built-in tool recipes.
func (b *Baker) ListTools() []types.ToolRecipeInfo {
	return ListRecipes()
}

// Bake creates a reusable derived Windows container image with the requested dev tools.
func (b *Baker) Bake(ctx context.Context, req types.BakeImageRequest) (*types.BakeImageResult, error) {
	start := time.Now()

	targetRef := strings.TrimSpace(req.TargetImage)
	if targetRef == "" {
		return nil, errors.New("target_image cannot be empty (e.g. lockaway/servercore-dev:latest)")
	}
	if len(req.Tools) == 0 && strings.TrimSpace(req.SetupScript) == "" {
		return nil, errors.New("at least one tool or setup_script must be specified")
	}

	if !req.Force {
		if existing, err := b.store.Get(targetRef); err == nil {
			emit(b.progress, "bake-cached", fmt.Sprintf("image %s already exists (use force=true to rebuild)", existing.Reference))
			return &types.BakeImageResult{
				Image:      *existing,
				DurationMS: time.Since(start).Milliseconds(),
			}, nil
		}
	}

	tools, err := ResolveSpecs(req.Tools)
	if err != nil {
		return nil, err
	}

	isolation := req.Isolation
	if isolation == "" {
		isolation = runtime.DefaultIsolationForHost(runtime.DetectHostOS())
	}
	if err := isolation.Validate(); err != nil {
		return nil, err
	}

	baseRef := strings.TrimSpace(req.BaseImage)
	if baseRef == "" {
		selected, selErr := runtime.SelectBaseImage(runtime.DetectHostOS(), isolation)
		if selErr != nil {
			return nil, selErr
		}
		baseRef = selected
	}

	// Resolve desired layer format (auto -> cimfs when supported by host).
	layerFmt := strings.ToLower(strings.TrimSpace(req.LayerFormat))
	wantCimFS := false
	switch layerFmt {
	case "", "auto":
		wantCimFS = image.IsCimFSSupported()
	case "cimfs", "cim":
		if !image.IsCimFSSupported() {
			return nil, errors.New("layer_format=cimfs requested, but CimFS is not supported on this Windows host")
		}
		wantCimFS = true
	case "wcifs":
		wantCimFS = false
	default:
		return nil, fmt.Errorf("unsupported layer_format %q (expected auto, cimfs, or wcifs)", req.LayerFormat)
	}

	// Step 1: Ensure base Windows image is unpacked locally (with pristine CimFS if desired).
	emit(b.progress, "base-image", fmt.Sprintf("ensuring base image %s", baseRef))
	baseImg, err := b.store.Ensure(ctx, baseRef, func(stage, detail string) {
		emit(b.progress, stage, detail)
	})
	if err != nil {
		return nil, fmt.Errorf("ensure base image %q: %w", baseRef, err)
	}
	if wantCimFS && baseImg.CimPath == "" {
		upgraded, cimErr := b.store.EnsureImageCim(ctx, baseImg, func(stage, detail string) {
			emit(b.progress, stage, detail)
		})
		if cimErr != nil {
			if layerFmt == "cimfs" || layerFmt == "cim" {
				return nil, fmt.Errorf("prepare base CimFS image %q: %w", baseRef, cimErr)
			}
			emit(b.progress, "cimfs-fallback", fmt.Sprintf("base image CimFS unavailable (%v); baking as wcifs", cimErr))
			wantCimFS = false
		} else {
			baseImg = upgraded
		}
	}

	// Step 2: Download all requested tool archives on the host into .lockaway/cache/downloads.
	if len(tools) > 0 {
		if err := b.cache.EnsureAll(ctx, tools, b.progress); err != nil {
			return nil, err
		}
	}

	// Step 3: Launch temporary provisioning container with host download cache mounted read-only.
	// Provisioning uses wcifs base layers so hcsshim.ExportLayer produces a pristine transport
	// folder that can be cleanly imported into both wcifs and Forked CimFS.
	buildID := "bake-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	emit(b.progress, "container-start", fmt.Sprintf("starting provisioning container %s (isolation=%s)", buildID, isolation))

	var mounts []types.MountSpec
	if len(tools) > 0 {
		mounts = append(mounts, types.MountSpec{
			HostPath:      b.cache.Dir(),
			ContainerPath: CacheMountPath,
			ReadOnly:      true,
		})
	}

	var bakeNetPolicy *types.NetworkPolicy
	if !req.EnableNetwork {
		bakeNetPolicy = &types.NetworkPolicy{Mode: types.NetworkModeNone}
	}
	provisionImg := *baseImg
	provisionImg.CimPath = "" // ExportLayer requires wcifs parent layers for clean diff transport export.
	handle, err := b.rt.Create(ctx, runtime.CreateOptions{
		ID:            buildID,
		Image:         &provisionImg,
		Isolation:     isolation,
		Hostname:      "lockaway-bake",
		Mounts:        mounts,
		EnableNetwork: req.EnableNetwork,
		NetworkPolicy: bakeNetPolicy,
	})
	if err != nil {
		return nil, fmt.Errorf("start provisioning container: %w", err)
	}

	committable, ok := handle.(runtime.CommittableHandle)
	if !ok {
		_ = handle.Destroy(context.Background())
		return nil, errors.New("container runtime does not support layer committing")
	}

	committed := false
	defer func() {
		if !committed {
			_ = handle.Destroy(context.Background())
		}
	}()

	// Step 4: Install each built-in tool inside the container.
	toolSpecs := make([]string, 0, len(tools))
	for _, tool := range tools {
		emit(b.progress, "install", fmt.Sprintf("installing %s into %s", tool.Spec, tool.InstallDir))
		res, err := handle.Exec(ctx, runtime.ExecOptions{
			Shell:   types.ShellPowerShell,
			Command: tool.InstallScript,
			WorkDir: `C:\`,
			Timeout: 30 * time.Minute,
		})
		if err != nil {
			return nil, fmt.Errorf("install %s: %w", tool.Spec, err)
		}
		if res.TimedOut || res.ExitCode != 0 {
			return nil, fmt.Errorf("install %s failed (exit=%d, timedOut=%v): stdout=%s stderr=%s",
				tool.Spec, res.ExitCode, res.TimedOut, strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr))
		}
		toolSpecs = append(toolSpecs, tool.Spec)
	}

	// Step 5: Persist Machine PATH & environment variables into the container's registry hive.
	if len(tools) > 0 {
		emit(b.progress, "env", "persisting Machine PATH and environment variables")
		envScript := BuildMachineEnvScript(tools)
		res, err := handle.Exec(ctx, runtime.ExecOptions{
			Shell:   types.ShellPowerShell,
			Command: envScript,
			WorkDir: `C:\`,
			Timeout: 60 * time.Second,
		})
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("persist Machine PATH failed: err=%v exit=%d stderr=%s", err, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
	}

	// Step 6: Run optional user setup_script.
	if strings.TrimSpace(req.SetupScript) != "" {
		emit(b.progress, "setup-script", "executing custom setup_script")
		res, err := handle.Exec(ctx, runtime.ExecOptions{
			Shell:   types.ShellPowerShell,
			Command: req.SetupScript,
			WorkDir: `C:\`,
			Timeout: 15 * time.Minute,
		})
		if err != nil {
			return nil, fmt.Errorf("custom setup_script: %w", err)
		}
		if res.TimedOut || res.ExitCode != 0 {
			return nil, fmt.Errorf("custom setup_script failed (exit=%d, timedOut=%v): stdout=%s stderr=%s",
				res.ExitCode, res.TimedOut, strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr))
		}
	}

	// Step 7: Verify every installed tool using a fresh shell inheriting the persisted Machine PATH.
	versions := make(map[string]string, len(tools))
	for _, tool := range tools {
		emit(b.progress, "verify", fmt.Sprintf("verifying %s", tool.Name))
		res, err := handle.Exec(ctx, runtime.ExecOptions{
			Shell:   types.ShellPowerShell,
			Command: tool.VerifyCommand,
			WorkDir: `C:\`,
			Timeout: 60 * time.Second,
		})
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("verify %s failed: err=%v exit=%d stdout=%s stderr=%s",
				tool.Name, err, res.ExitCode, strings.TrimSpace(res.Stdout), strings.TrimSpace(res.Stderr))
		}
		versions[tool.Name] = strings.TrimSpace(strings.ReplaceAll(res.Stdout, "\r\n", " | "))
	}

	// Step 8: Stream the baked scratch diff directly via official hcsshim ociwclayer.ExportLayerToTar
	// into a single permanent read-only layer (wcifs + optional Forked CimFS in one pass).
	layerSeed := fmt.Sprintf("%s|%s|%s|%d", baseImg.Digest, targetRef, strings.Join(toolSpecs, ","), time.Now().UnixNano())
	sum := sha256.Sum256([]byte(layerSeed))
	newLayerID := hex.EncodeToString(sum[:])

	emit(b.progress, "commit", fmt.Sprintf("committing single tool layer %s (cimfs=%v)", newLayerID[:12], wantCimFS))
	committed = true

	pr, pw := io.Pipe()
	exportErrCh := make(chan error, 1)
	go func() {
		expErr := committable.ExportLayerTar(ctx, pw)
		_ = pw.CloseWithError(expErr)
		exportErrCh <- expErr
	}()

	newLayerPath, cimPath, cimMetaDir, nBytes, importErr := b.store.ImportBakedLayerFromTar(ctx, pr, newLayerID, baseImg, wantCimFS)
	_ = pr.Close()
	exportErr := <-exportErrCh
	if importErr != nil {
		return nil, fmt.Errorf("import baked layer %s: %w (exportErr=%v)", newLayerID[:12], importErr, exportErr)
	}
	if exportErr != nil {
		return nil, fmt.Errorf("export baked layer %s: %w", newLayerID[:12], exportErr)
	}

	var cimMetasTopDown []string
	if cimPath != "" && cimMetaDir != "" {
		cimMetasTopDown = append([]string{cimMetaDir}, baseImg.CimMetaPaths...)
		emit(b.progress, "cimfs-done", fmt.Sprintf("single tool layer ready (%.1f MiB, wcifs+cimfs)", float64(nBytes)/(1024*1024)))
	}

	// Step 9: Register derived image and automatically prune superseded tool layers so only
	// one active tool layer is retained per baked image by default.
	imgInfo, err := b.store.RegisterDerivedImageWithCim(targetRef, baseImg, newLayerPath, cimPath, cimMetasTopDown, toolSpecs)
	if err != nil {
		return nil, fmt.Errorf("register baked image: %w", err)
	}
	if pruned, pErr := b.store.PruneUnusedLayers(); pErr == nil && pruned > 0 {
		emit(b.progress, "prune", fmt.Sprintf("pruned %d superseded layer(s)", pruned))
	}

	emit(b.progress, "bake-done", fmt.Sprintf("baked image %s (%d layers, format=%s, tools=%v)", imgInfo.Reference, len(imgInfo.LayerPaths), imgInfo.LayerFormat, imgInfo.Tools))
	return &types.BakeImageResult{
		Image:        *imgInfo,
		ToolVersions: versions,
		DurationMS:   time.Since(start).Milliseconds(),
	}, nil
}
