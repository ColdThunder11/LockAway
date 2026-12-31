package runtime

import (
	"encoding/base64"
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestBuildCommandLine(t *testing.T) {
	script := "$x = 'hello \"world\"'\nWrite-Output $x"
	cmdLine, err := BuildCommandLine(types.ShellPowerShell, script)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	const prefix = "powershell.exe -NoLogo -NoProfile -NonInteractive -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand "
	if !strings.HasPrefix(cmdLine, prefix) {
		t.Fatalf("unexpected powershell command line: %q", cmdLine)
	}

	rawB64 := strings.TrimPrefix(cmdLine, prefix)
	decodedBytes, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		t.Fatalf("invalid base64: %v", err)
	}
	u16 := make([]uint16, len(decodedBytes)/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(decodedBytes[i*2:])
	}
	gotScript := string(utf16.Decode(u16))
	wantScript := "$ProgressPreference = 'SilentlyContinue'\n" + script
	if gotScript != wantScript {
		t.Fatalf("round-trip script mismatch: got %q, want %q", gotScript, wantScript)
	}

	cmdRes, err := BuildCommandLine(types.ShellCmd, `echo hello && dir "C:\Program Files"`)
	if err != nil {
		t.Fatalf("unexpected cmd error: %v", err)
	}
	if cmdRes != `cmd.exe /D /S /C "echo hello && dir "C:\Program Files""` {
		t.Fatalf("unexpected cmd line: %q", cmdRes)
	}

	pwshRes, err := BuildCommandLine(types.ShellPwsh, `Write-Output "pwsh7"`)
	if err != nil {
		t.Fatalf("unexpected pwsh error: %v", err)
	}
	if !strings.HasPrefix(pwshRes, "pwsh.exe -NoLogo -NoProfile -NonInteractive -OutputFormat Text -ExecutionPolicy Bypass -EncodedCommand ") {
		t.Fatalf("unexpected pwsh command line: %q", pwshRes)
	}

	rawRes, err := BuildCommandLine(types.ShellRaw, `whoami.exe /all`)
	if err != nil {
		t.Fatalf("unexpected raw error: %v", err)
	}
	if rawRes != `whoami.exe /all` {
		t.Fatalf("unexpected raw line: %q", rawRes)
	}

	bashScript := "echo \"hi 'world'\"\r\nexit 0"
	bashRes, err := BuildCommandLine("bash", bashScript)
	if err != nil {
		t.Fatalf("unexpected gitbash error: %v", err)
	}
	const bashPrefix = `bash.exe --noprofile --norc -c "source <(printf %s `
	const bashSuffix = ` | base64 -d)"`
	if !strings.HasPrefix(bashRes, bashPrefix) || !strings.HasSuffix(bashRes, bashSuffix) {
		t.Fatalf("unexpected gitbash command line: %q", bashRes)
	}
	bashB64 := strings.TrimSuffix(strings.TrimPrefix(bashRes, bashPrefix), bashSuffix)
	decodedBash, err := base64.StdEncoding.DecodeString(bashB64)
	if err != nil {
		t.Fatalf("invalid gitbash base64: %v", err)
	}
	if string(decodedBash) != "echo \"hi 'world'\"\nexit 0" {
		t.Fatalf("gitbash script mismatch (expected CRLF normalized to LF): got %q", string(decodedBash))
	}

	interactiveBash, err := BuildInteractiveCommandLine("git-bash", "")
	if err != nil || interactiveBash != "bash.exe --noprofile --norc -i" {
		t.Fatalf("unexpected interactive gitbash command line: %q err=%v", interactiveBash, err)
	}

	if _, err := BuildCommandLine(types.ShellPowerShell, "   "); err == nil {
		t.Fatal("expected error for empty command")
	}
}

func TestSanitizeHostname(t *testing.T) {
	if got := SanitizeHostname("", "12345678-abcd-ef00"); got != "la-12345678ab" {
		t.Fatalf("got %q, want %q", got, "la-12345678ab")
	}
	if got := SanitizeHostname("very-long-hostname-exceeding-limit", "id"); len(got) > 15 {
		t.Fatalf("hostname exceeded 15 chars: %q", got)
	}
	if got := SanitizeHostname("my_bad.host!name", "id"); got != "mybadhostname" {
		t.Fatalf("got %q, want %q", got, "mybadhostname")
	}
}

func TestLimitedBuffer(t *testing.T) {
	lb := newLimitedBuffer(8)
	n, err := lb.Write([]byte("12345"))
	if err != nil || n != 5 {
		t.Fatalf("write 1 failed: n=%d err=%v", n, err)
	}
	if lb.Truncated() {
		t.Fatal("should not be truncated yet")
	}
	n, err = lb.Write([]byte("67890"))
	if err != nil || n != 5 {
		t.Fatalf("write 2 failed: n=%d err=%v", n, err)
	}
	if !lb.Truncated() {
		t.Fatal("expected truncated=true")
	}
	if lb.String() != "12345678" {
		t.Fatalf("got %q, want %q", lb.String(), "12345678")
	}
}
