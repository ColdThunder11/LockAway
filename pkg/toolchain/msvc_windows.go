//go:build windows

package toolchain

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	vs2022BuildToolsURL = "https://aka.ms/vs/17/release/vs_buildtools.exe"
	vsLayoutReadyMarker = ".lockaway-layout-ready"
)

// ensureVS2022BuildToolsLayout downloads the official Visual Studio 2022 (v17.14 / MSVC v143)
// Build Tools bootstrapper on the host and creates a reusable offline layout containing:
//   - Microsoft.VisualStudio.Workload.VCTools (MSBuild, VCTargets, vswhere)
//   - Microsoft.VisualStudio.Component.VC.Tools.x86.x64 (MSVC 14.44 x64 cl.exe/link.exe/CRT)
//   - Microsoft.VisualStudio.Component.Windows11SDK.26100 (Windows 11 SDK + UCRT)
//
// This satisfies native extension builds for Python 3.12 (setuptools/pip), Node.js 22 (node-gyp/MSBuild),
// and Rust (x86_64-pc-windows-msvc) without requiring internet access inside the container.
func (c *DownloadCache) ensureVS2022BuildToolsLayout(ctx context.Context, layoutDirName string, progress ProgressFunc) error {
	lock := c.fileLock(layoutDirName)
	lock.Lock()
	defer lock.Unlock()

	layoutDir := filepath.Join(c.dir, layoutDirName)
	readyPath := filepath.Join(layoutDir, vsLayoutReadyMarker)
	if _, err := os.Stat(readyPath); err == nil {
		if _, err := findVSLayoutSetupExe(layoutDir); err == nil {
			if err := exportHostMicrosoftCerts(ctx, layoutDir); err != nil {
				return fmt.Errorf("export host Microsoft certs for offline VS layout: %w", err)
			}
			emit(progress, "download-cached", fmt.Sprintf("VS 2022 Build Tools offline layout %s already cached", layoutDirName))
			return nil
		}
	}

	bootstrapper := filepath.Join(c.dir, "vs_buildtools_17.exe")
	if st, err := os.Stat(bootstrapper); err != nil || st.Size() == 0 {
		emit(progress, "download", fmt.Sprintf("downloading VS 2022 Build Tools bootstrapper from %s", vs2022BuildToolsURL))
		if err := c.downloadToFileWithFallback(ctx, vs2022BuildToolsURL, bootstrapper, "vs_buildtools"); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(layoutDir, 0o755); err != nil {
		return fmt.Errorf("create VS layout dir: %w", err)
	}

	emit(progress, "msvc-layout", fmt.Sprintf("creating official VS 2022 Build Tools offline layout in %s (first time takes several minutes)", layoutDir))
	args := []string{
		"--layout", layoutDir,
		"--add", "Microsoft.VisualStudio.Workload.VCTools",
		"--add", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64",
		"--add", "Microsoft.VisualStudio.Component.Windows11SDK.26100",
		"--lang", "en-US",
		"--quiet", "--wait", "--norestart",
	}
	cmd := exec.CommandContext(ctx, bootstrapper, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("vs_buildtools --layout failed: %w (%s)", err, strings.TrimSpace(string(output)))
	}

	if _, err := findVSLayoutSetupExe(layoutDir); err != nil {
		return fmt.Errorf("VS layout completed but setup executable is missing in %s: %w", layoutDir, err)
	}
	if err := exportHostMicrosoftCerts(ctx, layoutDir); err != nil {
		return fmt.Errorf("export host Microsoft certs for offline VS layout: %w", err)
	}
	if err := os.WriteFile(readyPath, []byte("ok\n"), 0o644); err != nil {
		return err
	}
	emit(progress, "download-done", fmt.Sprintf("cached VS 2022 Build Tools offline layout (%s)", layoutDirName))
	return nil
}

// exportHostMicrosoftCerts exports Microsoft root and intermediate CA certificates
// (e.g. Microsoft Windows Code Signing PCA 2024) from the host certificate stores
// into <layoutDir>\certificates\{root,ca} so air-gapped Windows containers can verify
// the Authenticode/OPC signatures of vs_installer.opc and layout manifests offline.
func exportHostMicrosoftCerts(ctx context.Context, layoutDir string) error {
	caDir := filepath.Join(layoutDir, "certificates", "ca")
	rootDir := filepath.Join(layoutDir, "certificates", "root")
	marker := filepath.Join(layoutDir, "certificates", ".lockaway-host-certs-synced")
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	if err := os.MkdirAll(caDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return err
	}
	ps := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$caDir = '%s'
$rootDir = '%s'
Get-ChildItem Cert:\LocalMachine\CA, Cert:\CurrentUser\CA -ErrorAction SilentlyContinue |
    Where-Object { $_.Subject -like '*Microsoft*' } |
    Sort-Object Thumbprint -Unique |
    ForEach-Object {
        [IO.File]::WriteAllBytes((Join-Path $caDir ($_.Thumbprint + '.cer')), $_.RawData)
    }
Get-ChildItem Cert:\LocalMachine\Root, Cert:\CurrentUser\Root -ErrorAction SilentlyContinue |
    Where-Object { $_.Subject -like '*Microsoft*' } |
    Sort-Object Thumbprint -Unique |
    ForEach-Object {
        [IO.File]::WriteAllBytes((Join-Path $rootDir ($_.Thumbprint + '.cer')), $_.RawData)
    }
`, strings.ReplaceAll(caDir, "'", "''"), strings.ReplaceAll(rootDir, "'", "''"))
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("powershell cert export failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return os.WriteFile(marker, []byte("ok\n"), 0o644)
}

func findVSLayoutSetupExe(layoutDir string) (string, error) {
	for _, name := range []string{"vs_setup.exe", "vs_buildtools.exe"} {
		p := filepath.Join(layoutDir, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}

func (c *DownloadCache) downloadToFileWithFallback(ctx context.Context, url, dstPath, label string) error {
	_, err := c.downloadWithRetry(ctx, DownloadAsset{
		Label:       label,
		DownloadURL: url,
		ArchiveName: filepath.Base(dstPath),
	}, dstPath, nil)
	return err
}
