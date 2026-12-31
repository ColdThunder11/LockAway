//go:build windows

package image

import (
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func TestSelectBestWindowsManifest(t *testing.T) {
	manifests := []v1.Descriptor{
		{
			Digest:   v1.Hash{Algorithm: "sha256", Hex: "linux"},
			Platform: &v1.Platform{OS: "linux", Architecture: "amd64"},
		},
		{
			Digest:   v1.Hash{Algorithm: "sha256", Hex: "17763"},
			Platform: &v1.Platform{OS: "windows", Architecture: "amd64", OSVersion: "10.0.17763.5000"},
		},
		{
			Digest:   v1.Hash{Algorithm: "sha256", Hex: "20348"},
			Platform: &v1.Platform{OS: "windows", Architecture: "amd64", OSVersion: "10.0.20348.2849"},
		},
		{
			Digest:   v1.Hash{Algorithm: "sha256", Hex: "26100"},
			Platform: &v1.Platform{OS: "windows", Architecture: "amd64", OSVersion: "10.0.26100.1742"},
		},
	}

	got, err := selectBestWindowsManifest(manifests, 20348)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Digest.Hex != "20348" {
		t.Fatalf("expected exact build 20348, got %s", got.Digest.Hex)
	}

	// Host on newer build 22631 should pick highest compatible <= host (20348).
	got, err = selectBestWindowsManifest(manifests, 22631)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Digest.Hex != "20348" {
		t.Fatalf("expected highest compatible build 20348, got %s", got.Digest.Hex)
	}
}

func TestReverseStringsAndChainID(t *testing.T) {
	got := reverseStrings([]string{"base", "mid", "top"})
	want := []string{"top", "mid", "base"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d: got %q, want %q", i, got[i], want[i])
		}
	}

	c1 := computeChainID("", "sha256:aaa")
	c2 := computeChainID(c1, "sha256:bbb")
	if c1 == "" || c2 == "" || c1 == c2 {
		t.Fatalf("unexpected chain IDs: %q, %q", c1, c2)
	}
}

func TestFindUtilityVMPathTopDown(t *testing.T) {
	tmp := t.TempDir()
	base := filepath.Join(tmp, "base")
	top := filepath.Join(tmp, "top")
	if err := os.MkdirAll(filepath.Join(base, "UtilityVM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(top, "UtilityVM"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Top layer wins over base layer.
	got := findUtilityVMPath([]string{top, base})
	if got != filepath.Join(top, "UtilityVM") {
		t.Fatalf("expected top UtilityVM path, got %q", got)
	}
}
