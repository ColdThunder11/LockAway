package runtime

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// BuildCommandLine constructs the Windows command line executed inside the container.
// For PowerShell, UTF-16LE base64 -EncodedCommand is used so multi-line scripts, quotes,
// variables, and pipes are passed faithfully without shell-escaping corruption.
func BuildCommandLine(shell types.ShellType, command string) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("command cannot be empty")
	}
	normShell, err := types.NormalizeShell(shell)
	if err != nil {
		return "", err
	}
	return buildShellCommandLine(normShell, command, false)
}

// BuildInteractiveCommandLine builds a command line suitable for interactive sessions
// (WebSocket exec / interactive background processes). When command is empty, it launches
// an interactive shell (powershell.exe / pwsh.exe / cmd.exe / bash.exe); when command is non-empty,
// it omits -NonInteractive so scripts and REPLs can read stdin interactively.
func BuildInteractiveCommandLine(shell types.ShellType, command string) (string, error) {
	normShell, err := types.NormalizeShell(shell)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(command) == "" {
		switch normShell {
		case types.ShellPowerShell:
			return "powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass", nil
		case types.ShellPwsh:
			return "pwsh.exe -NoLogo -NoProfile", nil
		case types.ShellCmd:
			return "cmd.exe /D", nil
		case types.ShellGitBash:
			return "bash.exe --noprofile --norc -i", nil
		case types.ShellRaw:
			return "", fmt.Errorf("command cannot be empty when shell is %q", types.ShellRaw)
		default:
			return "", fmt.Errorf("unsupported shell %q", shell)
		}
	}
	return buildShellCommandLine(normShell, command, true)
}

func buildShellCommandLine(normShell types.ShellType, command string, interactive bool) (string, error) {
	switch normShell {
	case types.ShellPowerShell, types.ShellPwsh:
		exe := "powershell.exe"
		if normShell == types.ShellPwsh {
			exe = "pwsh.exe"
		}
		encoded := EncodePowerShellUTF16LE("$ProgressPreference = 'SilentlyContinue'\n" + command)
		if interactive {
			return exe + " -NoLogo -NoProfile -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand " + encoded, nil
		}
		return exe + " -NoLogo -NoProfile -NonInteractive -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand " + encoded, nil
	case types.ShellCmd:
		return fmt.Sprintf(`cmd.exe /D /S /C "%s"`, command), nil
	case types.ShellGitBash:
		return buildGitBashExecCommandLine(command), nil
	case types.ShellRaw:
		return command, nil
	default:
		return "", fmt.Errorf("unsupported shell %q", normShell)
	}
}

// buildGitBashExecCommandLine encodes a bash script as UTF-8 Base64 (with CRLF normalized to LF)
// and executes it via process substitution so quotes, newlines, variables, UTF-8 text, exit codes,
// working directory, and stdin are all preserved faithfully across Windows CreateProcess.
func buildGitBashExecCommandLine(command string) string {
	normalized := strings.ReplaceAll(command, "\r\n", "\n")
	encoded := base64.StdEncoding.EncodeToString([]byte(normalized))
	return fmt.Sprintf(`bash.exe --noprofile --norc -c "source <(printf %%s %s | base64 -d)"`, encoded)
}

// EncodePowerShellUTF16LE encodes a PowerShell script as UTF-16LE Base64 for -EncodedCommand.
func EncodePowerShellUTF16LE(script string) string {
	runes := utf16.Encode([]rune(script))
	buf := make([]byte, len(runes)*2)
	for i, r := range runes {
		binary.LittleEndian.PutUint16(buf[i*2:], r)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// SanitizeHostname returns a valid Windows NetBIOS/DNS container hostname (<= 15 chars).
func SanitizeHostname(requested, id string) string {
	candidate := strings.TrimSpace(requested)
	if candidate == "" {
		short := strings.TrimPrefix(strings.ToLower(id), "la-")
		short = strings.ReplaceAll(short, "-", "")
		if len(short) > 10 {
			short = short[:10]
		}
		candidate = "la-" + short
	}

	var b strings.Builder
	for _, r := range candidate {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	clean := strings.Trim(b.String(), "-")
	if clean == "" {
		clean = "lockaway"
	}
	if len(clean) > 15 {
		clean = strings.TrimRight(clean[:15], "-")
	}
	if clean == "" {
		return "lockaway"
	}
	return clean
}

// limitedBuffer captures at most maxBytes of output while silently discarding overflow
// so container processes never block on full pipes.
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func newLimitedBuffer(maxBytes int) *limitedBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	return &limitedBuffer{maxBytes: maxBytes}
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	origLen := len(p)
	remaining := l.maxBytes - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if len(p) > remaining {
		_, _ = l.buf.Write(p[:remaining])
		l.truncated = true
		return origLen, nil
	}
	_, _ = l.buf.Write(p)
	return origLen, nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *limitedBuffer) Truncated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.truncated
}
