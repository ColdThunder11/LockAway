//go:build windows

package runtime

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coldthunder11/lockaway/pkg/hcsv2"
	"github.com/coldthunder11/lockaway/pkg/types"
)

// NormalizeContainerFilePath validates and normalizes a Windows path inside a container
// (e.g. "C:\work\app.py" or "/work/app.py" -> "C:\work\app.py").
func NormalizeContainerFilePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("file path cannot be empty")
	}
	p = strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(p, `\`) && !strings.HasPrefix(p, `\\`) {
		p = "C:" + p
	}
	if len(p) < 3 || p[1] != ':' || p[2] != '\\' {
		return "", fmt.Errorf("container path must be an absolute Windows path (e.g. C:\\work\\file.txt): %q", raw)
	}
	drive := strings.ToUpper(p[:1])
	if drive[0] < 'A' || drive[0] > 'Z' {
		return "", fmt.Errorf("invalid drive letter in container path %q", raw)
	}
	// Clean the relative part so ".." cannot escape the drive root.
	cleanedRel := filepath.Clean(`\` + p[3:])
	cleanedRel = strings.TrimPrefix(cleanedRel, `\`)
	if cleanedRel == "" || cleanedRel == "." {
		return "", fmt.Errorf("container file path cannot be a drive root: %q", raw)
	}
	return drive + `:\` + cleanedRel, nil
}

// resolveMountPath checks if normPath falls inside one of the container's bind mounts.
// Returns (hostPath, readOnly, matched).
func resolveMountPath(normPath string, mounts []types.MountSpec) (string, bool, bool) {
	lowerTarget := strings.ToLower(normPath)
	var bestMount *types.MountSpec
	bestLen := -1

	for i := range mounts {
		mp := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(mounts[i].ContainerPath), "/", `\`), `\`)
		if mp == "" {
			continue
		}
		lowerMP := strings.ToLower(mp)
		if lowerTarget == lowerMP || strings.HasPrefix(lowerTarget, lowerMP+`\`) {
			if len(lowerMP) > bestLen {
				bestLen = len(lowerMP)
				bestMount = &mounts[i]
			}
		}
	}
	if bestMount == nil {
		return "", false, false
	}

	mp := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(bestMount.ContainerPath), "/", `\`), `\`)
	rel := strings.TrimPrefix(normPath[len(mp):], `\`)
	hostRoot := filepath.Clean(bestMount.HostPath)
	hostPath := filepath.Join(hostRoot, rel)
	// Containment check against traversal.
	if !strings.EqualFold(hostPath, hostRoot) && !strings.HasPrefix(strings.ToLower(hostPath), strings.ToLower(hostRoot)+`\`) {
		return "", false, false
	}
	return hostPath, bestMount.ReadOnly, true
}

// resolveVolumeHostPath maps a C:\... container path to the host wcifs volume path
// (\\?\Volume{GUID}\...) for Process-isolated containers.
func resolveVolumeHostPath(volumePath, normPath string) (string, bool) {
	if volumePath == "" || !strings.HasPrefix(strings.ToUpper(normPath), `C:\`) {
		return "", false
	}
	rel := normPath[3:]
	base := strings.TrimRight(volumePath, `\`)
	return base + `\` + rel, true
}

// ReadFile reads a file from the container disk (text or binary).
// Fast path: uses host bind-mount path or Process-isolation wcifs volume (<1ms).
// Fallback: streams Base64 over HCS CreateProcess stdout (works identically in Hyper-V isolation).
func (c *hcsContainer) ReadFile(ctx context.Context, containerPath string, offset, maxBytes int64) (*FileData, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	mounts := append([]types.MountSpec(nil), c.mounts...)
	volPath := c.volumePath
	c.mu.Unlock()

	normPath, err := NormalizeContainerFilePath(containerPath)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		offset = 0
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}
	if maxBytes > MaxTransferFileBytes {
		maxBytes = MaxTransferFileBytes
	}

	// Fast path 1: file resides inside a host-mounted directory (both Process & Hyper-V).
	if hostPath, _, matched := resolveMountPath(normPath, mounts); matched {
		return readHostFile(hostPath, normPath, offset, maxBytes)
	}

	// Fast path 2: Process-isolated container C:\ volume mounted on host.
	if c.isolation == types.IsolationProcess {
		if volFile, ok := resolveVolumeHostPath(volPath, normPath); ok {
			return readHostFile(volFile, normPath, offset, maxBytes)
		}
	}

	// Universal path (Hyper-V isolation / non-C drives): use persistent in-container file helper
	// (avoids spawning powershell.exe per file), falling back to one-shot Exec if helper fails.
	if data, err := c.readFileViaPersistentHelper(ctx, normPath, offset, maxBytes); err == nil {
		return data, nil
	} else if strings.Contains(err.Error(), "file not found") || strings.Contains(err.Error(), "is a directory") {
		return nil, err
	}
	return c.readFileViaExec(ctx, normPath, offset, maxBytes)
}

// WriteFile writes raw bytes to a file on the container disk, creating parent directories as needed.
func (c *hcsContainer) WriteFile(ctx context.Context, containerPath string, data []byte, appendMode bool) (int64, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return 0, fmt.Errorf("container %s is already destroyed", c.id)
	}
	mounts := append([]types.MountSpec(nil), c.mounts...)
	volPath := c.volumePath
	c.mu.Unlock()

	normPath, err := NormalizeContainerFilePath(containerPath)
	if err != nil {
		return 0, err
	}
	if int64(len(data)) > MaxTransferFileBytes {
		return 0, fmt.Errorf("file payload too large (%d bytes, max %d bytes)", len(data), MaxTransferFileBytes)
	}

	// Fast path 1: file resides inside a host-mounted directory (both Process & Hyper-V).
	if hostPath, readOnly, matched := resolveMountPath(normPath, mounts); matched {
		if readOnly {
			return 0, fmt.Errorf("container path %q is inside a read-only mount", normPath)
		}
		return writeHostFile(hostPath, data, appendMode)
	}

	// Fast path 2: Process-isolated container C:\ volume mounted on host.
	if c.isolation == types.IsolationProcess {
		if volFile, ok := resolveVolumeHostPath(volPath, normPath); ok {
			return writeHostFile(volFile, data, appendMode)
		}
	}

	// Universal path (Hyper-V isolation / non-C drives): use persistent in-container file helper
	// (avoids spawning powershell.exe per file), falling back to one-shot Exec if helper fails.
	if n, err := c.writeFileViaPersistentHelper(ctx, normPath, data, appendMode); err == nil {
		return n, nil
	}
	return c.writeFileViaExec(ctx, normPath, data, appendMode)
}

func readHostFile(hostPath, displayPath string, offset, maxBytes int64) (*FileData, error) {
	fi, err := os.Stat(hostPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found in container: %s", displayPath)
		}
		return nil, fmt.Errorf("stat %s: %w", displayPath, err)
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("path is a directory, not a file: %s", displayPath)
	}

	totalSize := fi.Size()
	if offset >= totalSize {
		return &FileData{
			Path:      displayPath,
			Data:      []byte{},
			TotalSize: totalSize,
			Truncated: false,
		}, nil
	}

	f, err := os.Open(hostPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", displayPath, err)
	}
	defer f.Close()

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, fmt.Errorf("seek %s: %w", displayPath, err)
		}
	}

	buf, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", displayPath, err)
	}
	truncated := int64(len(buf)) > maxBytes
	if truncated {
		buf = buf[:maxBytes]
	}

	return &FileData{
		Path:      displayPath,
		Data:      buf,
		TotalSize: totalSize,
		Truncated: truncated,
	}, nil
}

func writeHostFile(hostPath string, data []byte, appendMode bool) (int64, error) {
	parent := filepath.Dir(hostPath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return 0, fmt.Errorf("create parent directory: %w", err)
	}

	flags := os.O_CREATE | os.O_WRONLY
	if appendMode {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}

	f, err := os.OpenFile(hostPath, flags, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open file for write: %w", err)
	}
	n, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return 0, writeErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return int64(n), nil
}

func (c *hcsContainer) readFileViaExec(ctx context.Context, normPath string, offset, maxBytes int64) (*FileData, error) {
	escapedPath := strings.ReplaceAll(normPath, "'", "''")
	script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$p = '%s'
if (-not (Test-Path -LiteralPath $p)) { [Console]::Error.WriteLine('NOT_FOUND'); exit 2 }
$item = Get-Item -LiteralPath $p
if ($item.PSIsContainer) { [Console]::Error.WriteLine('IS_DIR'); exit 3 }
$total = $item.Length
$off = [int64]%d
$max = [int64]%d
$fs = [System.IO.File]::Open($p, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite)
try {
    if ($off -ge $total) {
        [Console]::Out.WriteLine("SIZE:$total|TRUNC:0")
        exit 0
    }
    if ($off -gt 0) { $null = $fs.Seek($off, [System.IO.SeekOrigin]::Begin) }
    $rem = $total - $off
    $trunc = 0
    if ($rem -gt $max) { $toRead = [int]$max; $trunc = 1 } else { $toRead = [int]$rem }
    $buf = New-Object byte[] $toRead
    $pos = 0
    while ($pos -lt $toRead) {
        $n = $fs.Read($buf, $pos, $toRead - $pos)
        if ($n -le 0) { break }
        $pos += $n
    }
    if ($pos -lt $toRead) {
        $actual = New-Object byte[] $pos
        [Array]::Copy($buf, $actual, $pos)
        $buf = $actual
    }
    [Console]::Out.WriteLine("SIZE:$total|TRUNC:$trunc")
    [Console]::Out.Write([Convert]::ToBase64String($buf))
} finally {
    $fs.Close()
}
`, escapedPath, offset, maxBytes)

	// Base64 expands data by ~4/3; add headroom for header line.
	maxOut := int((maxBytes*4)/3) + 4096
	out, err := c.Exec(ctx, ExecOptions{
		Command:        script,
		Shell:          types.ShellPowerShell,
		WorkDir:        `C:\`,
		Timeout:        60 * time.Second,
		MaxOutputBytes: maxOut,
	})
	if err != nil {
		return nil, err
	}
	if out.ExitCode == 2 {
		return nil, fmt.Errorf("file not found in container: %s", normPath)
	}
	if out.ExitCode == 3 {
		return nil, fmt.Errorf("path is a directory, not a file: %s", normPath)
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("read file %s failed (exit=%d): %s", normPath, out.ExitCode, strings.TrimSpace(out.Stderr))
	}

	raw := strings.ReplaceAll(out.Stdout, "\r\n", "\n")
	idx := strings.IndexByte(raw, '\n')
	if idx < 0 {
		return nil, fmt.Errorf("unexpected read header from container: %q", raw)
	}
	header := strings.TrimSpace(raw[:idx])
	b64Body := strings.TrimSpace(raw[idx+1:])

	var totalSize int64
	var truncated bool
	for _, part := range strings.Split(header, "|") {
		if strings.HasPrefix(part, "SIZE:") {
			totalSize, _ = strconv.ParseInt(strings.TrimPrefix(part, "SIZE:"), 10, 64)
		} else if strings.HasPrefix(part, "TRUNC:") {
			truncated = strings.TrimPrefix(part, "TRUNC:") == "1"
		}
	}

	var decoded []byte
	if b64Body != "" {
		decoded, err = base64.StdEncoding.DecodeString(b64Body)
		if err != nil {
			return nil, fmt.Errorf("decode file bytes for %s: %w", normPath, err)
		}
	}
	return &FileData{
		Path:      normPath,
		Data:      decoded,
		TotalSize: totalSize,
		Truncated: truncated,
	}, nil
}

func (c *hcsContainer) writeFileViaExec(ctx context.Context, normPath string, data []byte, appendMode bool) (int64, error) {
	escapedPath := strings.ReplaceAll(normPath, "'", "''")
	fileMode := "Create"
	if appendMode {
		fileMode = "Append"
	}
	script := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$p = '%s'
$dir = [System.IO.Path]::GetDirectoryName($p)
if ($dir -and -not (Test-Path -LiteralPath $dir)) {
    $null = [System.IO.Directory]::CreateDirectory($dir)
}
$sb = New-Object System.Text.StringBuilder
while ($true) {
    $line = [Console]::In.ReadLine()
    if ($null -eq $line -or $line -eq 'END') { break }
    $null = $sb.Append($line)
}
$b64 = $sb.ToString().Trim()
if ($b64.Length -gt 0) {
    $bytes = [Convert]::FromBase64String($b64)
} else {
    $bytes = [byte[]]@()
}
$fs = [System.IO.File]::Open($p, [System.IO.FileMode]::%s, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)
try {
    if ($bytes.Length -gt 0) { $fs.Write($bytes, 0, $bytes.Length) }
} finally {
    $fs.Close()
}
[Console]::Out.Write($bytes.Length)
`, escapedPath, fileMode)

	b64Payload := base64.StdEncoding.EncodeToString(data) + "\nEND\n"
	out, err := c.Exec(ctx, ExecOptions{
		Command: script,
		Shell:   types.ShellPowerShell,
		WorkDir: `C:\`,
		Stdin:   b64Payload,
		Timeout: 60 * time.Second,
	})
	if err != nil {
		return 0, err
	}
	if out.ExitCode != 0 {
		return 0, fmt.Errorf("write file %s failed (exit=%d): %s", normPath, out.ExitCode, strings.TrimSpace(out.Stderr))
	}
	return int64(len(data)), nil
}

// CopyFromHost performs a one-time copy of a host file or directory into a running container's
// filesystem with no persistent bind mount or two-way sync:
//   - Process isolation: copies directly into the container's mounted scratch volume (or writable bind mount).
//   - Hyper-V isolation: for small single files (<= 8 MiB) uses direct writeFileViaExec; for directories or
//     large files temporarily attaches a read-only VSMB share, copies inside the container, and immediately
//     detaches the temporary share.
func (c *hcsContainer) CopyFromHost(ctx context.Context, hostPath, containerPath string) (*CopyResult, error) {
	absHost, err := filepath.Abs(strings.TrimSpace(hostPath))
	if err != nil {
		return nil, fmt.Errorf("resolve host_path %q: %w", hostPath, err)
	}
	srcInfo, err := os.Stat(absHost)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("host_path not found: %s", absHost)
		}
		return nil, fmt.Errorf("stat host_path %q: %w", absHost, err)
	}

	normDest, err := NormalizeContainerFilePath(containerPath)
	if err != nil {
		return nil, fmt.Errorf("invalid container_path: %w", err)
	}

	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	mounts := append([]types.MountSpec(nil), c.mounts...)
	volPath := c.volumePath
	iso := c.isolation
	c.mu.Unlock()

	// Fast path 1: destination falls inside an existing host bind mount.
	if mountedDst, readOnly, matched := resolveMountPath(normDest, mounts); matched {
		if readOnly {
			return nil, fmt.Errorf("container path %q is inside a read-only mount", normDest)
		}
		files, bytes, finalDest, err := copyHostToHost(ctx, absHost, srcInfo, mountedDst, normDest)
		if err != nil {
			return nil, err
		}
		return &CopyResult{
			HostPath:      absHost,
			ContainerPath: finalDest,
			IsDir:         srcInfo.IsDir(),
			FilesCopied:   files,
			BytesCopied:   bytes,
		}, nil
	}

	// Fast path 2: Process isolation C:\ scratch volume mounted on host.
	if iso == types.IsolationProcess {
		if volDst, ok := resolveVolumeHostPath(volPath, normDest); ok {
			files, bytes, finalDest, err := copyHostToHost(ctx, absHost, srcInfo, volDst, normDest)
			if err != nil {
				return nil, err
			}
			return &CopyResult{
				HostPath:      absHost,
				ContainerPath: finalDest,
				IsDir:         srcInfo.IsDir(),
				FilesCopied:   files,
				BytesCopied:   bytes,
			}, nil
		}
	}

	// Hyper-V isolation (or non-C drive):
	// Single small file (<= 8 MiB) without needing a transient VSMB share.
	if !srcInfo.IsDir() && srcInfo.Size() <= 8*1024*1024 {
		data, err := os.ReadFile(absHost)
		if err != nil {
			return nil, fmt.Errorf("read host file %q: %w", absHost, err)
		}
		finalDest := normDest
		// Check if normDest is an existing directory inside the container so copying a file
		// into an existing dir places it at <dir>\<basename>.
		if isDir, _ := c.isContainerDirViaExec(ctx, normDest); isDir {
			finalDest = normDest + `\` + filepath.Base(absHost)
		}
		n, err := c.writeFileViaExec(ctx, finalDest, data, false)
		if err != nil {
			return nil, err
		}
		return &CopyResult{
			HostPath:      absHost,
			ContainerPath: finalDest,
			IsDir:         false,
			FilesCopied:   1,
			BytesCopied:   n,
		}, nil
	}

	// Hyper-V directory or large file: transient read-only VSMB share -> in-container copy -> immediate detach.
	return c.copyFromHostViaTransientVSMB(ctx, absHost, srcInfo, normDest)
}

func copyHostToHost(ctx context.Context, srcPath string, srcInfo os.FileInfo, dstHostPath, displayDest string) (int, int64, string, error) {
	if !srcInfo.IsDir() {
		finalHost := dstHostPath
		finalDisplay := displayDest
		if fi, err := os.Stat(dstHostPath); err == nil && fi.IsDir() {
			base := filepath.Base(srcPath)
			finalHost = filepath.Join(dstHostPath, base)
			finalDisplay = strings.TrimRight(displayDest, `\`) + `\` + base
		}
		n, err := copySingleFile(srcPath, finalHost)
		if err != nil {
			return 0, 0, "", err
		}
		return 1, n, finalDisplay, nil
	}

	if err := os.MkdirAll(dstHostPath, 0o755); err != nil {
		return 0, 0, "", fmt.Errorf("create destination directory %s: %w", displayDest, err)
	}

	var files int
	var totalBytes int64
	err := filepath.WalkDir(srcPath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Skip symlinks/reparse points to avoid escaping the source tree or looping.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcPath, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstHostPath, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		n, err := copySingleFile(p, target)
		if err != nil {
			return err
		}
		files++
		totalBytes += n
		return nil
	})
	if err != nil {
		return 0, 0, "", fmt.Errorf("copy directory %q -> %s: %w", srcPath, displayDest, err)
	}
	return files, totalBytes, displayDest, nil
}

func copySingleFile(srcPath, dstPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return 0, fmt.Errorf("create parent dir: %w", err)
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, fmt.Errorf("open source %q: %w", srcPath, err)
	}
	defer in.Close()

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("create destination %q: %w", dstPath, err)
	}
	n, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return n, nil
}

func (c *hcsContainer) isContainerDirViaExec(ctx context.Context, normPath string) (bool, error) {
	escaped := strings.ReplaceAll(normPath, "'", "''")
	out, err := c.Exec(ctx, ExecOptions{
		Command: fmt.Sprintf(`if (Test-Path -LiteralPath '%s' -PathType Container) { Write-Output 'DIR' } else { Write-Output 'NO' }`, escaped),
		Shell:   types.ShellPowerShell,
		WorkDir: `C:\`,
		Timeout: 15 * time.Second,
	})
	if err != nil || out.ExitCode != 0 {
		return false, err
	}
	return strings.TrimSpace(out.Stdout) == "DIR", nil
}

func (c *hcsContainer) attachTransientVSMB(ctx context.Context, hostDir, prefix string, readOnly bool) (string, func(), error) {
	c.mu.Lock()
	if c.isDestroyedLocked() || c.uvmSystem == nil {
		c.mu.Unlock()
		return "", nil, fmt.Errorf("hyperv container %s is not active for copy", c.id)
	}
	c.vsmbCounter++
	shareName := fmt.Sprintf("%s%x", prefix, c.vsmbCounter)
	tmpContainerMount := fmt.Sprintf(`C:\Windows\Temp\la-%s`, shareName)
	uvmSys := c.uvmSystem
	ctrSys := c.v2System
	c.mu.Unlock()

	if err := addUVMVSMBShare(ctx, uvmSys, shareName, hostDir, readOnly); err != nil {
		return "", nil, fmt.Errorf("hyperv transient copy AddVSMB(%s): %w", hostDir, err)
	}

	guestPath := hcsv2.VSMBSharePrefix + shareName
	if err := modifySiloMappedDir(ctx, ctrSys, hcsv2.RequestTypeAdd, guestPath, tmpContainerMount, readOnly); err != nil {
		_ = removeUVMVSMBShare(context.Background(), uvmSys, shareName)
		return "", nil, fmt.Errorf("hyperv transient copy MappedDirectories Add: %w", err)
	}

	var once sync.Once
	detach := func() {
		once.Do(func() {
			_ = modifySiloMappedDir(context.Background(), ctrSys, hcsv2.RequestTypeRemove, guestPath, tmpContainerMount, readOnly)
			_ = removeUVMVSMBShare(context.Background(), uvmSys, shareName)
		})
	}
	return tmpContainerMount, detach, nil
}

func buildPSCopyDirScript(srcRoot, dstRoot string, emitStats bool) string {
	statsTail := ""
	if emitStats {
		statsTail = `Write-Output ("FILES:$files|BYTES:$bytes|DEST:$dstRoot")`
	}
	return fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$srcRoot = '%s'
$dstRoot = '%s'
if (-not (Test-Path -LiteralPath $dstRoot)) {
    $null = [System.IO.Directory]::CreateDirectory($dstRoot)
}
$files = 0
$bytes = [int64]0
$rootPrefix = $srcRoot.TrimEnd('\') + '\'
$stack = New-Object System.Collections.Generic.Stack[string]
$stack.Push($srcRoot)
while ($stack.Count -gt 0) {
    $cur = $stack.Pop()
    foreach ($sub in [System.IO.Directory]::GetDirectories($cur)) {
        if (([System.IO.File]::GetAttributes($sub) -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) { continue }
        $rel = $sub.Substring($rootPrefix.Length)
        $null = [System.IO.Directory]::CreateDirectory((Join-Path $dstRoot $rel))
        $stack.Push($sub)
    }
    foreach ($f in [System.IO.Directory]::GetFiles($cur)) {
        if (([System.IO.File]::GetAttributes($f) -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) { continue }
        $rel = $f.Substring($rootPrefix.Length)
        $target = Join-Path $dstRoot $rel
        [System.IO.File]::Copy($f, $target, $true)
        $files++
        $bytes += (New-Object System.IO.FileInfo $target).Length
    }
}
%s
`, srcRoot, dstRoot, statsTail)
}

func (c *hcsContainer) copyFromHostViaTransientVSMB(ctx context.Context, absHost string, srcInfo os.FileInfo, normDest string) (*CopyResult, error) {
	hostShareDir := absHost
	singleFileName := ""
	if !srcInfo.IsDir() {
		hostShareDir = filepath.Dir(absHost)
		singleFileName = filepath.Base(absHost)
	}

	tmpContainerMount, detach, err := c.attachTransientVSMB(ctx, hostShareDir, "cp", true)
	if err != nil {
		return nil, err
	}
	defer detach()

	escapedMount := strings.ReplaceAll(tmpContainerMount, "'", "''")
	escapedDest := strings.ReplaceAll(normDest, "'", "''")
	escapedFile := strings.ReplaceAll(singleFileName, "'", "''")

	var script string
	if !srcInfo.IsDir() {
		script = fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$src = Join-Path '%s' '%s'
$dst = '%s'
if (Test-Path -LiteralPath $dst -PathType Container) {
    $dst = Join-Path $dst '%s'
}
$parent = [System.IO.Path]::GetDirectoryName($dst)
if ($parent -and -not (Test-Path -LiteralPath $parent)) {
    $null = [System.IO.Directory]::CreateDirectory($parent)
}
[System.IO.File]::Copy($src, $dst, $true)
$len = (Get-Item -LiteralPath $dst).Length
Write-Output ("FILES:1|BYTES:$len|DEST:$dst")
`, escapedMount, escapedFile, escapedDest, escapedFile)
	} else {
		script = buildPSCopyDirScript(escapedMount, escapedDest, true)
	}

	out, err := c.Exec(ctx, ExecOptions{
		Command: script,
		Shell:   types.ShellPowerShell,
		WorkDir: `C:\`,
		Timeout: 5 * time.Minute,
	})
	if err != nil {
		return nil, fmt.Errorf("hyperv copy exec: %w", err)
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("hyperv copy failed (exit=%d): %s", out.ExitCode, strings.TrimSpace(out.Stderr))
	}

	var filesCopied int
	var bytesCopied int64
	finalDest := normDest
	for _, line := range strings.Split(strings.ReplaceAll(out.Stdout, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "FILES:") {
			continue
		}
		for _, part := range strings.Split(line, "|") {
			switch {
			case strings.HasPrefix(part, "FILES:"):
				filesCopied, _ = strconv.Atoi(strings.TrimPrefix(part, "FILES:"))
			case strings.HasPrefix(part, "BYTES:"):
				bytesCopied, _ = strconv.ParseInt(strings.TrimPrefix(part, "BYTES:"), 10, 64)
			case strings.HasPrefix(part, "DEST:"):
				if d := strings.TrimSpace(strings.TrimPrefix(part, "DEST:")); d != "" {
					finalDest = d
				}
			}
		}
	}

	return &CopyResult{
		HostPath:      absHost,
		ContainerPath: finalDest,
		IsDir:         srcInfo.IsDir(),
		FilesCopied:   filesCopied,
		BytesCopied:   bytesCopied,
	}, nil
}

// CopyToHost performs a one-time copy of a container file or directory out to the host filesystem
// with no persistent bind mount or two-way sync:
//   - Process isolation: copies directly from the container's mounted scratch volume (or bind mount).
//   - Hyper-V isolation: for small single files (<= 8 MiB) uses readFileViaExec; for directories or
//     large files attaches a brand-new isolated temporary VSMB staging directory, copies inside the
//     container, immediately detaches the share, and transfers the staged contents to hostPath.
func (c *hcsContainer) CopyToHost(ctx context.Context, containerPath, hostPath string) (*CopyResult, error) {
	normSrc, err := NormalizeContainerFilePath(containerPath)
	if err != nil {
		return nil, fmt.Errorf("invalid container_path: %w", err)
	}
	absHostDest, err := filepath.Abs(strings.TrimSpace(hostPath))
	if err != nil {
		return nil, fmt.Errorf("resolve host_path %q: %w", hostPath, err)
	}

	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	mounts := append([]types.MountSpec(nil), c.mounts...)
	volPath := c.volumePath
	iso := c.isolation
	c.mu.Unlock()

	// Fast path 1: source resides inside an existing host bind mount.
	if mountedSrc, _, matched := resolveMountPath(normSrc, mounts); matched {
		srcInfo, err := os.Stat(mountedSrc)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("container path not found: %s", normSrc)
			}
			return nil, fmt.Errorf("stat container path %s: %w", normSrc, err)
		}
		files, bytes, finalHost, err := copyHostToHost(ctx, mountedSrc, srcInfo, absHostDest, absHostDest)
		if err != nil {
			return nil, err
		}
		return &CopyResult{
			HostPath:      finalHost,
			ContainerPath: normSrc,
			IsDir:         srcInfo.IsDir(),
			FilesCopied:   files,
			BytesCopied:   bytes,
		}, nil
	}

	// Fast path 2: Process isolation C:\ scratch volume mounted on host.
	if iso == types.IsolationProcess {
		if volSrc, ok := resolveVolumeHostPath(volPath, normSrc); ok {
			srcInfo, err := os.Stat(volSrc)
			if err != nil {
				if os.IsNotExist(err) {
					return nil, fmt.Errorf("container path not found: %s", normSrc)
				}
				return nil, fmt.Errorf("stat container path %s: %w", normSrc, err)
			}
			files, bytes, finalHost, err := copyHostToHost(ctx, volSrc, srcInfo, absHostDest, absHostDest)
			if err != nil {
				return nil, err
			}
			return &CopyResult{
				HostPath:      finalHost,
				ContainerPath: normSrc,
				IsDir:         srcInfo.IsDir(),
				FilesCopied:   files,
				BytesCopied:   bytes,
			}, nil
		}
	}

	// Hyper-V isolation (or non-C drive): probe source type & size inside container.
	isDir, size, err := c.statContainerPathViaExec(ctx, normSrc)
	if err != nil {
		return nil, err
	}

	// Small single file fast path (<= 8 MiB) without needing a transient VSMB share.
	if !isDir && size <= 8*1024*1024 {
		fd, err := c.readFileViaExec(ctx, normSrc, 0, size+1)
		if err != nil {
			return nil, err
		}
		finalHost := absHostDest
		if fi, statErr := os.Stat(absHostDest); statErr == nil && fi.IsDir() {
			finalHost = filepath.Join(absHostDest, filepath.Base(normSrc))
		}
		n, err := writeHostFile(finalHost, fd.Data, false)
		if err != nil {
			return nil, err
		}
		return &CopyResult{
			HostPath:      finalHost,
			ContainerPath: normSrc,
			IsDir:         false,
			FilesCopied:   1,
			BytesCopied:   n,
		}, nil
	}

	return c.copyToHostViaTransientVSMB(ctx, normSrc, isDir, absHostDest)
}

func (c *hcsContainer) statContainerPathViaExec(ctx context.Context, normPath string) (isDir bool, size int64, err error) {
	escaped := strings.ReplaceAll(normPath, "'", "''")
	out, err := c.Exec(ctx, ExecOptions{
		Command: fmt.Sprintf(`$p = '%s'; if (-not (Test-Path -LiteralPath $p)) { Write-Output 'NOT_FOUND'; exit 2 }; $it = Get-Item -LiteralPath $p; if ($it.PSIsContainer) { Write-Output 'DIR' } else { Write-Output ('FILE:' + $it.Length) }`, escaped),
		Shell:   types.ShellPowerShell,
		WorkDir: `C:\`,
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return false, 0, err
	}
	if out.ExitCode == 2 || strings.TrimSpace(out.Stdout) == "NOT_FOUND" {
		return false, 0, fmt.Errorf("container path not found: %s", normPath)
	}
	if out.ExitCode != 0 {
		return false, 0, fmt.Errorf("stat container path %s failed (exit=%d): %s", normPath, out.ExitCode, strings.TrimSpace(out.Stderr))
	}
	line := strings.TrimSpace(out.Stdout)
	if line == "DIR" {
		return true, 0, nil
	}
	if strings.HasPrefix(line, "FILE:") {
		n, _ := strconv.ParseInt(strings.TrimPrefix(line, "FILE:"), 10, 64)
		return false, n, nil
	}
	return false, 0, fmt.Errorf("unexpected stat output for %s: %q", normPath, line)
}

func (c *hcsContainer) copyToHostViaTransientVSMB(ctx context.Context, normSrc string, isDir bool, absHostDest string) (*CopyResult, error) {
	// Stage into a brand-new empty temporary host directory so the container never gets write access
	// to any pre-existing host files or parent directories.
	stageDir, err := os.MkdirTemp("", "lockaway-cpout-*")
	if err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	tmpContainerMount, detach, err := c.attachTransientVSMB(ctx, stageDir, "co", false)
	if err != nil {
		return nil, err
	}
	defer detach()

	escapedSrc := strings.ReplaceAll(normSrc, "'", "''")
	escapedMount := strings.ReplaceAll(tmpContainerMount, "'", "''")
	baseName := filepath.Base(normSrc)
	escapedBase := strings.ReplaceAll(baseName, "'", "''")

	var script string
	if !isDir {
		script = fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$src = '%s'
$dst = Join-Path '%s' '%s'
[System.IO.File]::Copy($src, $dst, $true)
`, escapedSrc, escapedMount, escapedBase)
	} else {
		script = buildPSCopyDirScript(escapedSrc, escapedMount, false)
	}

	out, err := c.Exec(ctx, ExecOptions{
		Command: script,
		Shell:   types.ShellPowerShell,
		WorkDir: `C:\`,
		Timeout: 5 * time.Minute,
	})
	// Detach mount & VSMB share immediately before copying from staging dir to final host destination.
	detach()

	if err != nil {
		return nil, fmt.Errorf("hyperv copy-out exec: %w", err)
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("hyperv copy-out failed (exit=%d): %s", out.ExitCode, strings.TrimSpace(out.Stderr))
	}

	var stageSrc string
	if isDir {
		stageSrc = stageDir
	} else {
		stageSrc = filepath.Join(stageDir, baseName)
	}
	stageInfo, err := os.Stat(stageSrc)
	if err != nil {
		return nil, fmt.Errorf("stat staged copy-out source: %w", err)
	}
	files, bytes, finalHost, err := copyHostToHost(ctx, stageSrc, stageInfo, absHostDest, absHostDest)
	if err != nil {
		return nil, err
	}
	return &CopyResult{
		HostPath:      finalHost,
		ContainerPath: normSrc,
		IsDir:         isDir,
		FilesCopied:   files,
		BytesCopied:   bytes,
	}, nil
}
