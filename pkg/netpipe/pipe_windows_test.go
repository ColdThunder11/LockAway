//go:build windows

package netpipe

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	winio "github.com/Microsoft/go-winio"
)

func TestNormalizePipePath(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{`\\.\pipe\lockaway`, `\\.\pipe\lockaway`, true},
		{`npipe:////./pipe/lockaway`, `\\.\pipe\lockaway`, true},
		{`npipe://lockaway-test`, `\\.\pipe\lockaway-test`, true},
		{`http://127.0.0.1:8080`, "", false},
		{`none`, "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizePipePath(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("NormalizePipePath(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestBuildPipeSDDLAndListen(t *testing.T) {
	sddl, err := BuildPipeSDDL([]string{"BUILTIN\\Users"}, "")
	if err != nil {
		t.Fatalf("BuildPipeSDDL: %v", err)
	}
	if !strings.HasPrefix(sddl, "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GRGW;;;") {
		t.Fatalf("unexpected SDDL: %s", sddl)
	}

	pipeName := `\\.\pipe\lockaway-unit-test-pipe`
	ln, normPath, err := Listen(pipeName, []string{"IU"}, "")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()
	if normPath != pipeName {
		t.Fatalf("normPath=%q, want %q", normPath, pipeName)
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("PIPE_HTTP_OK"))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	hc := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return winio.DialPipeContext(ctx, normPath)
			},
		},
	}
	resp, err := hc.Get("http://lockaway.pipe/ping")
	if err != nil {
		t.Fatalf("HTTP GET over Named Pipe failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "PIPE_HTTP_OK" {
		t.Fatalf("unexpected body %q", string(body))
	}
}
