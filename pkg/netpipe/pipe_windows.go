//go:build windows

package netpipe

import (
	"fmt"
	"net"
	"strings"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const (
	// DefaultPipePath is the default Windows Named Pipe path for local LockAway access.
	DefaultPipePath = `\\.\pipe\lockaway`

	// DefaultInteractiveSDDL grants Full Control to LocalSystem (SY) and Administrators (BA),
	// and pipe Read/Write access to locally logged-on Interactive users (IU), while denying
	// network/anonymous/service accounts not explicitly listed.
	DefaultInteractiveSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GRGW;;;IU)"
)

// NormalizePipePath normalizes a pipe path or npipe:// URI into a Win32 \\.\pipe\<name> path.
// Returns ("", false) if raw is not a named pipe endpoint.
func NormalizePipePath(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "none") || strings.EqualFold(s, "off") {
		return "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, `\\.\pipe\`) {
		return `\\.\pipe\` + strings.TrimLeft(s[len(`\\.\pipe\`):], `\/`), true
	}
	if strings.HasPrefix(lower, "npipe://") {
		rest := strings.TrimPrefix(s[len("npipe://"):], "//")
		rest = strings.ReplaceAll(rest, "/", `\`)
		rest = strings.TrimLeft(rest, `\`)
		if strings.HasPrefix(strings.ToLower(rest), `.\pipe\`) {
			return `\\` + rest, true
		}
		if strings.HasPrefix(strings.ToLower(rest), `pipe\`) {
			return `\\.\` + rest, true
		}
		return `\\.\pipe\` + rest, true
	}
	return "", false
}

// BuildPipeSDDL constructs a protected Windows DACL SDDL string granting Full Control to
// LocalSystem (SY) and Administrators (BA), plus Read/Write (GRGW) to each specified Windows
// user/group account name or SID string in allowedAccounts.
// If customSDDL is non-empty, it is returned directly.
// If both customSDDL and allowedAccounts are empty, DefaultInteractiveSDDL is returned.
func BuildPipeSDDL(allowedAccounts []string, customSDDL string) (string, error) {
	if s := strings.TrimSpace(customSDDL); s != "" {
		return s, nil
	}
	var entries []string
	seen := make(map[string]bool)
	for _, raw := range allowedAccounts {
		acct := strings.TrimSpace(raw)
		if acct == "" {
			continue
		}
		sidStr, err := resolveAccountOrSID(acct)
		if err != nil {
			return "", err
		}
		key := strings.ToUpper(sidStr)
		if seen[key] {
			continue
		}
		seen[key] = true
		entries = append(entries, fmt.Sprintf("(A;;GRGW;;;%s)", sidStr))
	}
	if len(entries) == 0 {
		return DefaultInteractiveSDDL, nil
	}
	return "D:P(A;;GA;;;SY)(A;;GA;;;BA)" + strings.Join(entries, ""), nil
}

func resolveAccountOrSID(acct string) (string, error) {
	upper := strings.ToUpper(acct)
	// Accept well-known 2-letter SDDL trustees directly.
	switch upper {
	case "IU", "AU", "BU", "WD", "SY", "BA", "CO", "AN":
		return upper, nil
	}
	if strings.HasPrefix(upper, "S-1-") {
		sid, err := windows.StringToSid(acct)
		if err != nil {
			return "", fmt.Errorf("invalid SID %q: %w", acct, err)
		}
		return sid.String(), nil
	}
	sid, _, _, err := windows.LookupSID("", acct)
	if err != nil {
		return "", fmt.Errorf("resolve Windows user/group %q to SID: %w", acct, err)
	}
	return sid.String(), nil
}

// Listen creates a Windows Named Pipe listener at pipePath protected by a kernel DACL SDDL.
func Listen(pipePath string, allowedUsers []string, customSDDL string) (net.Listener, string, error) {
	normPath, ok := NormalizePipePath(pipePath)
	if !ok {
		// Allow bare pipe name like "lockaway" when passed explicitly to --pipe.
		trimmed := strings.Trim(strings.TrimSpace(pipePath), `\/`)
		if trimmed == "" || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "off") {
			return nil, "", fmt.Errorf("empty named pipe path")
		}
		normPath = `\\.\pipe\` + trimmed
	}
	sddl, err := BuildPipeSDDL(allowedUsers, customSDDL)
	if err != nil {
		return nil, "", err
	}
	ln, err := winio.ListenPipe(normPath, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		InputBufferSize:    65536,
		OutputBufferSize:   65536,
	})
	if err != nil {
		return nil, "", fmt.Errorf("listen Windows Named Pipe %s: %w", normPath, err)
	}
	return ln, normPath, nil
}
