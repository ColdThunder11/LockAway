//go:build windows

package image

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
)

// defaultWindowsTransport builds an HTTP transport that respects HTTP_PROXY/HTTPS_PROXY
// first and falls back to the Windows user Internet Settings proxy when configured.
func defaultWindowsTransport() http.RoundTripper {
	return &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if u, err := http.ProxyFromEnvironment(req); err != nil || u != nil {
				return u, err
			}
			return windowsSystemProxy(req.URL)
		},
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func windowsSystemProxy(target *url.URL) (*url.URL, error) {
	if target == nil {
		return nil, nil
	}
	host := strings.ToLower(target.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return nil, nil
	}

	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return nil, nil
	}
	defer k.Close()

	enabled, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enabled == 0 {
		return nil, nil
	}
	rawServer, _, err := k.GetStringValue("ProxyServer")
	if err != nil || strings.TrimSpace(rawServer) == "" {
		return nil, nil
	}

	chosen := strings.TrimSpace(rawServer)
	if strings.Contains(chosen, "=") {
		scheme := strings.ToLower(target.Scheme)
		chosen = ""
		for _, part := range strings.Split(rawServer, ";") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) != 2 {
				continue
			}
			if strings.EqualFold(kv[0], scheme) {
				chosen = strings.TrimSpace(kv[1])
				break
			}
		}
		if chosen == "" {
			return nil, nil
		}
	}

	if !strings.Contains(chosen, "://") {
		chosen = "http://" + chosen
	}
	return url.Parse(chosen)
}
