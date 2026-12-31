//go:build windows

package main

import (
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientURLFromListenAddr(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"127.0.0.1:28473", "http://127.0.0.1:28473"},
		{":8080", "http://127.0.0.1:8080"},
		{"0.0.0.0:9000", "http://127.0.0.1:9000"},
		{"[::]:9001", "http://127.0.0.1:9001"},
		{"http://localhost:8080/", "http://localhost:8080"},
	}
	for _, tc := range cases {
		if got := clientURLFromListenAddr(tc.in); got != tc.want {
			t.Errorf("clientURLFromListenAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveRemoteClient_ExplicitAndServiceDiscovery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","warm_pool_size":1,"warm_pool_ready":1}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// 1. Explicit --remote flag always routes to remote service.
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	rf := registerRemoteClientFlags(fs)
	_ = fs.Parse([]string{"--remote", strings.TrimPrefix(srv.URL, "http://"), "--token", "tok123"})

	cli, url, tok, useRemote, err := resolveRemoteClient(rf, false)
	if err != nil || !useRemote || cli == nil || url != srv.URL || tok != "tok123" {
		t.Fatalf("unexpected explicit remote resolution: useRemote=%v url=%q tok=%q err=%v", useRemote, url, tok, err)
	}

	// 2. Auto-discovery via serviceMetadata file (using isolated test service name).
	const testSvcName = "LockAwayUnitTestDiscovery"
	t.Setenv("LOCKAWAY_SERVICE_NAME", testSvcName)
	defer removeServiceMetadata(testSvcName)

	if err := writeServiceMetadata(serviceMetadata{
		ServiceName:   testSvcName,
		URL:           srv.URL,
		TokenRequired: true,
	}); err != nil {
		t.Fatalf("writeServiceMetadata: %v", err)
	}

	// Missing required token should return an actionable error.
	fsNoTok := flag.NewFlagSet("test2", flag.ContinueOnError)
	rfNoTok := registerRemoteClientFlags(fsNoTok)
	_ = fsNoTok.Parse(nil)
	if _, _, _, _, err := resolveRemoteClient(rfNoTok, false); err == nil || !strings.Contains(err.Error(), "requires authentication") {
		t.Fatalf("expected token required error, got %v", err)
	}

	// Supplying token succeeds via auto-discovery!
	fsWithTok := flag.NewFlagSet("test3", flag.ContinueOnError)
	rfWithTok := registerRemoteClientFlags(fsWithTok)
	_ = fsWithTok.Parse([]string{"--token", "secret"})
	cli2, url2, tok2, useRemote2, err := resolveRemoteClient(rfWithTok, true)
	if err != nil || !useRemote2 || cli2 == nil || url2 != srv.URL || tok2 != "secret" {
		t.Fatalf("expected auto-discovered service client, got useRemote=%v url=%q tok=%q err=%v", useRemote2, url2, tok2, err)
	}
}
