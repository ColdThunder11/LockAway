//go:build windows

package runtime

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coldthunder11/lockaway/pkg/hcsv2"
	"github.com/coldthunder11/lockaway/pkg/types"
)

type pipeLineResult struct {
	line string
	err  error
}

// persistentFileHelper keeps a single warm PowerShell process inside a Hyper-V container
// to handle ReadFile / WriteFile requests in a few milliseconds without cold-starting
// powershell.exe (.NET CLR) on every file operation.
type persistentFileHelper struct {
	mu     sync.Mutex
	proc   *hcsv2.Process
	lineCh chan pipeLineResult
	closed bool
}

const fileHelperLoopScript = `
$ProgressPreference = 'SilentlyContinue'
$ErrorActionPreference = 'Stop'
[Console]::InputEncoding = [System.Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
while ($true) {
    $line = [Console]::In.ReadLine()
    if ($null -eq $line -or $line -eq 'QUIT') { break }
    $parts = $line.Split(' ', 4)
    $op = $parts[0]
    try {
        if ($op -eq 'R' -and $parts.Length -eq 4) {
            $off = [int64]$parts[1]
            $max = [int64]$parts[2]
            $p = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($parts[3]))
            if (-not (Test-Path -LiteralPath $p)) {
                [Console]::Out.WriteLine('NOT_FOUND')
                [Console]::Out.Flush()
                continue
            }
            $item = Get-Item -LiteralPath $p
            if ($item.PSIsContainer) {
                [Console]::Out.WriteLine('IS_DIR')
                [Console]::Out.Flush()
                continue
            }
            $total = $item.Length
            $fs = [System.IO.File]::Open($p, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite)
            try {
                if ($off -ge $total) {
                    [Console]::Out.WriteLine("OK $total 0 ")
                    [Console]::Out.Flush()
                    continue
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
                $b64 = if ($buf.Length -gt 0) { [Convert]::ToBase64String($buf) } else { '' }
                [Console]::Out.WriteLine("OK $total $trunc $b64")
                [Console]::Out.Flush()
            } finally {
                $fs.Close()
            }
        } elseif ($op -eq 'W' -and $parts.Length -ge 3) {
            $append = ($parts[1] -eq '1')
            $p = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($parts[2]))
            $b64Data = if ($parts.Length -ge 4) { $parts[3] } else { '' }
            $dir = [System.IO.Path]::GetDirectoryName($p)
            if ($dir -and -not (Test-Path -LiteralPath $dir)) {
                $null = [System.IO.Directory]::CreateDirectory($dir)
            }
            $bytes = if ($b64Data.Length -gt 0) { [Convert]::FromBase64String($b64Data) } else { [byte[]]@() }
            $mode = if ($append) { [System.IO.FileMode]::Append } else { [System.IO.FileMode]::Create }
            $fs = [System.IO.File]::Open($p, $mode, [System.IO.FileAccess]::Write, [System.IO.FileShare]::None)
            try {
                if ($bytes.Length -gt 0) { $fs.Write($bytes, 0, $bytes.Length) }
            } finally {
                $fs.Close()
            }
            [Console]::Out.WriteLine("OK $($bytes.Length)")
            [Console]::Out.Flush()
        } else {
            $eb = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes("unknown helper op: $op"))
            [Console]::Out.WriteLine("ERR $eb")
            [Console]::Out.Flush()
        }
    } catch {
        $eb = [Convert]::ToBase64String([System.Text.Encoding]::UTF8.GetBytes($_.Exception.Message))
        [Console]::Out.WriteLine("ERR $eb")
        [Console]::Out.Flush()
    }
}
`

func startPersistentFileHelper(sys *hcsv2.System) (*persistentFileHelper, error) {
	encoded := EncodePowerShellUTF16LE(fileHelperLoopScript)
	cmdLine := "powershell.exe -NoLogo -NoProfile -NonInteractive -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand " + encoded
	proc, err := sys.CreateProcess(&hcsv2.ProcessParameters{
		CommandLine:      cmdLine,
		WorkingDirectory: `C:\`,
		CreateStdInPipe:  true,
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	})
	if err != nil {
		return nil, fmt.Errorf("start persistent file helper: %w", err)
	}

	_, stdoutPipe, stderrPipe := proc.Stdio()
	if stderrPipe != nil {
		go func() {
			_, _ = io.Copy(io.Discard, stderrPipe)
			_ = stderrPipe.Close()
		}()
	}

	lineCh := make(chan pipeLineResult, 16)
	go func() {
		defer close(lineCh)
		if stdoutPipe == nil {
			return
		}
		defer stdoutPipe.Close()
		br := bufio.NewReaderSize(stdoutPipe, 64*1024)
		for {
			line, rErr := br.ReadString('\n')
			if line != "" || rErr != nil {
				lineCh <- pipeLineResult{line: strings.TrimRight(line, "\r\n"), err: rErr}
			}
			if rErr != nil {
				return
			}
		}
	}()

	return &persistentFileHelper{
		proc:   proc,
		lineCh: lineCh,
	}, nil
}

func (h *persistentFileHelper) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	proc := h.proc
	h.mu.Unlock()

	if proc != nil {
		_, _ = proc.WriteStdin([]byte("QUIT\n"))
		_ = proc.CloseStdin()
		_ = proc.Kill()
		_ = proc.Close()
	}
}

func (h *persistentFileHelper) roundTrip(ctx context.Context, reqLine string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return "", errors.New("persistent file helper is closed")
	}
	if _, err := h.proc.WriteStdin([]byte(reqLine + "\n")); err != nil {
		return "", err
	}
	select {
	case res, ok := <-h.lineCh:
		if !ok {
			return "", io.EOF
		}
		if res.err != nil && res.line == "" {
			return "", res.err
		}
		return res.line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (c *hcsContainer) getOrStartFileHelper() (*persistentFileHelper, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	if c.fileHelper != nil && !c.fileHelper.closed {
		fh := c.fileHelper
		c.mu.Unlock()
		return fh, nil
	}
	v2Sys := c.v2System
	c.mu.Unlock()

	fh, err := startPersistentFileHelper(v2Sys)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		fh.close()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	if c.fileHelper != nil && !c.fileHelper.closed {
		existing := c.fileHelper
		c.mu.Unlock()
		fh.close()
		return existing, nil
	}
	c.fileHelper = fh
	c.mu.Unlock()
	return fh, nil
}

func (c *hcsContainer) resetFileHelper(broken *persistentFileHelper) {
	if broken == nil {
		return
	}
	c.mu.Lock()
	if c.fileHelper == broken {
		c.fileHelper = nil
	}
	c.mu.Unlock()
	broken.close()
}

func (c *hcsContainer) readFileViaPersistentHelper(ctx context.Context, normPath string, offset, maxBytes int64) (*FileData, error) {
	fh, err := c.getOrStartFileHelper()
	if err != nil {
		return nil, err
	}

	pathB64 := base64.StdEncoding.EncodeToString([]byte(normPath))
	reqLine := fmt.Sprintf("R %d %d %s", offset, maxBytes, pathB64)
	resp, err := fh.roundTrip(ctx, reqLine)
	if err != nil {
		c.resetFileHelper(fh)
		return nil, err
	}

	switch {
	case resp == "NOT_FOUND":
		return nil, fmt.Errorf("file not found in container: %s", normPath)
	case resp == "IS_DIR":
		return nil, fmt.Errorf("path is a directory, not a file: %s", normPath)
	case strings.HasPrefix(resp, "ERR "):
		msgBytes, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(resp, "ERR "))
		return nil, fmt.Errorf("read file %s failed: %s", normPath, strings.TrimSpace(string(msgBytes)))
	case strings.HasPrefix(resp, "OK "):
		parts := strings.SplitN(resp, " ", 4)
		if len(parts) < 3 {
			c.resetFileHelper(fh)
			return nil, fmt.Errorf("malformed helper read response")
		}
		totalSize, _ := strconv.ParseInt(parts[1], 10, 64)
		truncated := parts[2] == "1"
		var decoded []byte
		if len(parts) == 4 && parts[3] != "" {
			decoded, err = base64.StdEncoding.DecodeString(parts[3])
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
	default:
		c.resetFileHelper(fh)
		return nil, fmt.Errorf("unexpected file helper response: %q", resp)
	}
}

func (c *hcsContainer) writeFileViaPersistentHelper(ctx context.Context, normPath string, data []byte, appendMode bool) (int64, error) {
	fh, err := c.getOrStartFileHelper()
	if err != nil {
		return 0, err
	}

	appendFlag := 0
	if appendMode {
		appendFlag = 1
	}
	pathB64 := base64.StdEncoding.EncodeToString([]byte(normPath))
	dataB64 := base64.StdEncoding.EncodeToString(data)
	reqLine := fmt.Sprintf("W %d %s %s", appendFlag, pathB64, dataB64)
	resp, err := fh.roundTrip(ctx, reqLine)
	if err != nil {
		c.resetFileHelper(fh)
		return 0, err
	}

	if strings.HasPrefix(resp, "OK ") {
		n, _ := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(resp, "OK ")), 10, 64)
		return n, nil
	}
	if strings.HasPrefix(resp, "ERR ") {
		msgBytes, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(resp, "ERR "))
		return 0, fmt.Errorf("write file %s failed: %s", normPath, strings.TrimSpace(string(msgBytes)))
	}
	c.resetFileHelper(fh)
	return 0, fmt.Errorf("unexpected file helper write response: %q", resp)
}

// --- Persistent Reusable Shell Session (eliminates per-Exec process/CLR startup cost) ---

type persistentShellSession struct {
	mu       sync.Mutex
	shell    types.ShellType
	proc     *hcsv2.Process
	stdoutCh chan pipeLineResult
	stderrCh chan pipeLineResult
	closed   bool
}

const psReusableLoopScript = `
$ProgressPreference = 'SilentlyContinue'
[Console]::InputEncoding = [System.Text.UTF8Encoding]::new($false)
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
while ($true) {
    $line = [Console]::In.ReadLine()
    if ($null -eq $line -or $line -eq 'QUIT') { break }
    $parts = $line.Split(' ', 3)
    if ($parts.Length -lt 3) { continue }
    $wd = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($parts[0]))
    $code = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($parts[1]))
    $sentinel = $parts[2]
    $rc = 0
    try {
        if ($wd -and (Test-Path -LiteralPath $wd)) {
            Set-Location -LiteralPath $wd
        }
        $global:LASTEXITCODE = 0
        $Error.Clear()
        $sb = [scriptblock]::Create($code)
        & $sb | Out-Host
        if ($null -ne $global:LASTEXITCODE -and $global:LASTEXITCODE -ne 0) {
            $rc = [int]$global:LASTEXITCODE
        } elseif (-not $?) {
            $rc = 1
        }
    } catch {
        [Console]::Error.WriteLine(($_ | Out-String))
        $rc = 1
    }
    [Console]::Out.WriteLine("${sentinel}:${rc}")
    [Console]::Out.Flush()
    [Console]::Error.WriteLine($sentinel)
    [Console]::Error.Flush()
}
`

const gitBashReusableLoopScript = `
while IFS=' ' read -r wd_b64 code_b64 sentinel; do
  [ "$wd_b64" = "QUIT" ] && break
  [ -z "$sentinel" ] && continue
  wd="$(printf %s "$wd_b64" | base64 -d)"
  if [ -n "$wd" ]; then cd "$wd" 2>/dev/null || true; fi
  source <(printf %s "$code_b64" | base64 -d)
  rc=$?
  printf '%s:%d\n' "$sentinel" "$rc"
  printf '%s\n' "$sentinel" >&2
done
`

func supportsReusableShell(shell types.ShellType) bool {
	switch shell {
	case types.ShellPowerShell, types.ShellPwsh, types.ShellGitBash:
		return true
	default:
		return false
	}
}

func startPersistentShellSession(sys *hcsv2.System, shell types.ShellType) (*persistentShellSession, error) {
	var cmdLine string
	switch shell {
	case types.ShellPowerShell:
		cmdLine = "powershell.exe -NoLogo -NoProfile -NonInteractive -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand " + EncodePowerShellUTF16LE(psReusableLoopScript)
	case types.ShellPwsh:
		cmdLine = "pwsh.exe -NoLogo -NoProfile -NonInteractive -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand " + EncodePowerShellUTF16LE(psReusableLoopScript)
	case types.ShellGitBash:
		cmdLine = buildGitBashExecCommandLine(gitBashReusableLoopScript)
	default:
		return nil, fmt.Errorf("reusable shell not supported for %q", shell)
	}

	proc, err := sys.CreateProcess(&hcsv2.ProcessParameters{
		CommandLine:      cmdLine,
		WorkingDirectory: `C:\`,
		CreateStdInPipe:  true,
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	})
	if err != nil {
		return nil, fmt.Errorf("start reusable %s shell: %w", shell, err)
	}

	_, stdoutPipe, stderrPipe := proc.Stdio()
	startReader := func(r io.ReadCloser) chan pipeLineResult {
		ch := make(chan pipeLineResult, 64)
		go func() {
			defer close(ch)
			if r == nil {
				return
			}
			defer r.Close()
			br := bufio.NewReaderSize(r, 32*1024)
			for {
				line, rErr := br.ReadString('\n')
				if line != "" || rErr != nil {
					ch <- pipeLineResult{line: line, err: rErr}
				}
				if rErr != nil {
					return
				}
			}
		}()
		return ch
	}

	return &persistentShellSession{
		shell:    shell,
		proc:     proc,
		stdoutCh: startReader(stdoutPipe),
		stderrCh: startReader(stderrPipe),
	}, nil
}

func (s *persistentShellSession) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	proc := s.proc
	s.mu.Unlock()

	if proc != nil {
		_, _ = proc.WriteStdin([]byte("QUIT\n"))
		_ = proc.CloseStdin()
		_ = proc.Kill()
		_ = proc.Close()
	}
}

func (s *persistentShellSession) exec(ctx context.Context, command, workDir string, maxBytes int) (*ExecOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("reusable shell session is closed")
	}

	start := time.Now()
	sentinel := "__LA_SENTINEL_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
	wdB64 := base64.StdEncoding.EncodeToString([]byte(workDir))
	code := command
	if s.shell == types.ShellGitBash {
		code = strings.ReplaceAll(code, "\r\n", "\n")
	}
	codeB64 := base64.StdEncoding.EncodeToString([]byte(code))
	reqLine := fmt.Sprintf("%s %s %s\n", wdB64, codeB64, sentinel)
	if _, err := s.proc.WriteStdin([]byte(reqLine)); err != nil {
		return nil, err
	}

	stdoutBuf := newLimitedBuffer(maxBytes)
	stderrBuf := newLimitedBuffer(maxBytes)
	outDone := false
	errDone := false
	exitCode := 0
	outPrefix := sentinel + ":"

	for !outDone || !errDone {
		var outCh chan pipeLineResult
		var errCh chan pipeLineResult
		if !outDone {
			outCh = s.stdoutCh
		}
		if !errDone {
			errCh = s.stderrCh
		}
		select {
		case res, ok := <-outCh:
			if !ok {
				return nil, io.EOF
			}
			trimmed := strings.TrimRight(res.line, "\r\n")
			if idx := strings.Index(trimmed, outPrefix); idx >= 0 {
				if idx > 0 {
					_, _ = stdoutBuf.Write([]byte(res.line[:idx]))
				}
				if codeInt, pErr := strconv.Atoi(trimmed[idx+len(outPrefix):]); pErr == nil {
					exitCode = codeInt
				}
				outDone = true
				continue
			}
			if res.line != "" {
				_, _ = stdoutBuf.Write([]byte(res.line))
			}
			if res.err != nil {
				return nil, res.err
			}
		case res, ok := <-errCh:
			if !ok {
				return nil, io.EOF
			}
			trimmed := strings.TrimRight(res.line, "\r\n")
			if idx := strings.Index(trimmed, sentinel); idx >= 0 {
				if idx > 0 {
					_, _ = stderrBuf.Write([]byte(res.line[:idx]))
				}
				errDone = true
				continue
			}
			if res.line != "" {
				_, _ = stderrBuf.Write([]byte(res.line))
			}
			if res.err != nil {
				return nil, res.err
			}
		case <-ctx.Done():
			return &ExecOutput{
				Stdout:     stdoutBuf.String(),
				Stderr:     stderrBuf.String(),
				ExitCode:   -1,
				TimedOut:   true,
				Truncated:  stdoutBuf.Truncated() || stderrBuf.Truncated(),
				DurationMS: time.Since(start).Milliseconds(),
			}, ctx.Err()
		}
	}

	return &ExecOutput{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		ExitCode:   exitCode,
		TimedOut:   false,
		Truncated:  stdoutBuf.Truncated() || stderrBuf.Truncated(),
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

func (c *hcsContainer) execViaReusableShell(ctx context.Context, shell types.ShellType, workDir string, opts ExecOptions) (*ExecOutput, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	if c.reusableShells == nil {
		c.reusableShells = make(map[types.ShellType]*persistentShellSession)
	}
	sess := c.reusableShells[shell]
	v2Sys := c.v2System
	c.mu.Unlock()

	if sess == nil || sess.closed {
		created, err := startPersistentShellSession(v2Sys, shell)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.isDestroyedLocked() {
			c.mu.Unlock()
			created.close()
			return nil, fmt.Errorf("container %s is already destroyed", c.id)
		}
		if existing := c.reusableShells[shell]; existing != nil && !existing.closed {
			sess = existing
			c.mu.Unlock()
			created.close()
		} else {
			c.reusableShells[shell] = created
			sess = created
			c.mu.Unlock()
		}
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	out, err := sess.exec(execCtx, opts.Command, workDir, opts.MaxOutputBytes)
	if err != nil {
		// Kill & drop the session if it timed out or broke mid-command so no state/process leaks.
		c.mu.Lock()
		if c.reusableShells[shell] == sess {
			delete(c.reusableShells, shell)
		}
		c.mu.Unlock()
		sess.close()
		if out != nil && out.TimedOut {
			return out, nil
		}
		return nil, err
	}
	return out, nil
}

func (c *hcsContainer) detachPersistentHelpersLocked() (*persistentFileHelper, []*persistentShellSession) {
	fh := c.fileHelper
	c.fileHelper = nil
	var shells []*persistentShellSession
	for k, s := range c.reusableShells {
		shells = append(shells, s)
		delete(c.reusableShells, k)
	}
	return fh, shells
}
