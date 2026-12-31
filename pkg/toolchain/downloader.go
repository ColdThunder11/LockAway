//go:build windows

package toolchain

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ProgressFunc receives download and provisioning progress messages.
type ProgressFunc func(stage, detail string)

// DownloadCache caches official Windows tool archives on the host under <dataDir>/cache/downloads
// so provisioning containers can install offline via read-only bind mounts.
type DownloadCache struct {
	dir          string
	client       *http.Client
	directClient *http.Client

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewDownloadCache creates a host-side tool archive cache.
func NewDownloadCache(dataDir string, transport http.RoundTripper) (*DownloadCache, error) {
	absRoot, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(absRoot, "cache", "downloads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create download cache dir: %w", err)
	}
	directTransport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &DownloadCache{
		dir: dir,
		client: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Minute,
		},
		directClient: &http.Client{
			Transport: directTransport,
			Timeout:   30 * time.Minute,
		},
		locks: make(map[string]*sync.Mutex),
	}, nil
}

// Dir returns the host directory containing cached installer/archive files.
func (c *DownloadCache) Dir() string {
	return c.dir
}

// EnsureAll downloads any missing tool archives into the local host cache.
func (c *DownloadCache) EnsureAll(ctx context.Context, tools []ResolvedTool, progress ProgressFunc) error {
	for _, tool := range tools {
		for _, asset := range tool.Downloads {
			if err := c.EnsureAsset(ctx, asset, progress); err != nil {
				return err
			}
		}
	}
	return nil
}

// EnsureAsset downloads a single asset if it is not already present in the cache.
func (c *DownloadCache) EnsureAsset(ctx context.Context, asset DownloadAsset, progress ProgressFunc) error {
	if asset.Kind == "vs2022-layout" {
		return c.ensureVS2022BuildToolsLayout(ctx, asset.ArchiveName, progress)
	}

	lock := c.fileLock(asset.ArchiveName)
	lock.Lock()
	defer lock.Unlock()

	dstPath := filepath.Join(c.dir, asset.ArchiveName)
	if st, err := os.Stat(dstPath); err == nil && st.Size() > 0 {
		emit(progress, "download-cached", fmt.Sprintf("%s already cached (%.1f MiB)", asset.ArchiveName, float64(st.Size())/(1024*1024)))
		return nil
	}

	emit(progress, "download", fmt.Sprintf("downloading %s from %s", asset.Label, asset.DownloadURL))

	written, err := c.downloadWithRetry(ctx, asset, dstPath, progress)
	if err != nil {
		return err
	}
	emit(progress, "download-done", fmt.Sprintf("cached %s (%.1f MiB)", asset.ArchiveName, float64(written)/(1024*1024)))
	return nil
}

func (c *DownloadCache) downloadWithRetry(ctx context.Context, asset DownloadAsset, dstPath string, progress ProgressFunc) (int64, error) {
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		hc := c.client
		if attempt == 2 {
			hc = c.directClient
			emit(progress, "download-retry", fmt.Sprintf("retrying %s via direct connection (attempt %d/%d)", asset.Label, attempt, maxAttempts))
		} else if attempt > 2 {
			emit(progress, "download-retry", fmt.Sprintf("retrying %s (attempt %d/%d)", asset.Label, attempt, maxAttempts))
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}

		written, err := c.downloadOnce(ctx, hc, asset, dstPath)
		if err == nil {
			return written, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
	}
	return 0, lastErr
}

func (c *DownloadCache) downloadOnce(ctx context.Context, hc *http.Client, asset DownloadAsset, dstPath string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.DownloadURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build request for %s: %w", asset.Label, err)
	}
	req.Header.Set("User-Agent", "LockAway/0.1")

	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", asset.Label, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download %s (%s): unexpected HTTP %d", asset.Label, asset.DownloadURL, resp.StatusCode)
	}

	tmpPath := dstPath + ".part"
	f, err := os.Create(tmpPath)
	if err != nil {
		return 0, fmt.Errorf("create temp file for %s: %w", asset.ArchiveName, err)
	}

	written, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("write %s: %w", asset.ArchiveName, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("close %s: %w", asset.ArchiveName, closeErr)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("finalize %s: %w", asset.ArchiveName, err)
	}
	return written, nil
}

func (c *DownloadCache) fileLock(name string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok := c.locks[name]; ok {
		return m
	}
	m := &sync.Mutex{}
	c.locks[name] = m
	return m
}

func emit(fn ProgressFunc, stage, detail string) {
	if fn != nil {
		fn(stage, detail)
	}
}
