//go:build windows

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestNormalizeContainerFilePath(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{`C:\work\app.py`, `C:\work\app.py`, false},
		{`c:/work/sub/../app.py`, `C:\work\app.py`, false},
		{`/tmp/out.txt`, `C:\tmp\out.txt`, false},
		{`C:\..\..\Windows\System32\drivers\etc\hosts`, `C:\Windows\System32\drivers\etc\hosts`, false},
		{`C:\`, "", true},
		{`relative\file.txt`, "", true},
		{``, "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeContainerFilePath(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("NormalizeContainerFilePath(%q): expected error, got %q", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("NormalizeContainerFilePath(%q): unexpected err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeContainerFilePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveMountPathAndHostReadWrite(t *testing.T) {
	tmp := t.TempDir()
	mounts := []types.MountSpec{
		{HostPath: tmp, ContainerPath: `C:\work`, ReadOnly: false},
	}

	hostPath, ro, matched := resolveMountPath(`C:\work\sub\hello.txt`, mounts)
	if !matched || ro {
		t.Fatalf("expected matched rw mount, got matched=%v ro=%v", matched, ro)
	}
	wantHost := filepath.Join(tmp, "sub", "hello.txt")
	if hostPath != wantHost {
		t.Fatalf("got %q, want %q", hostPath, wantHost)
	}

	n, err := writeHostFile(hostPath, []byte("hello "), false)
	if err != nil || n != 6 {
		t.Fatalf("writeHostFile: n=%d err=%v", n, err)
	}
	n, err = writeHostFile(hostPath, []byte("world"), true)
	if err != nil || n != 5 {
		t.Fatalf("writeHostFile append: n=%d err=%v", n, err)
	}

	fd, err := readHostFile(hostPath, `C:\work\sub\hello.txt`, 0, 5)
	if err != nil {
		t.Fatalf("readHostFile: %v", err)
	}
	if string(fd.Data) != "hello" || fd.TotalSize != 11 || !fd.Truncated {
		t.Fatalf("unexpected FileData: %+v", fd)
	}
	if _, err := os.Stat(wantHost); err != nil {
		t.Fatalf("expected file on host: %v", err)
	}
}

func TestCopyHostToHost_FileAndDir(t *testing.T) {
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()

	// 1. Single file copy to explicit file path.
	singleSrc := filepath.Join(srcRoot, "hello.txt")
	if err := os.WriteFile(singleSrc, []byte("HELLO_FILE"), 0o644); err != nil {
		t.Fatalf("write singleSrc: %v", err)
	}
	fi, _ := os.Stat(singleSrc)
	files, bytes, display, err := copyHostToHost(context.Background(), singleSrc, fi, filepath.Join(dstRoot, "copied.txt"), `C:\work\copied.txt`)
	if err != nil || files != 1 || bytes != 10 || display != `C:\work\copied.txt` {
		t.Fatalf("single file copy failed: files=%d bytes=%d display=%q err=%v", files, bytes, display, err)
	}
	got, _ := os.ReadFile(filepath.Join(dstRoot, "copied.txt"))
	if string(got) != "HELLO_FILE" {
		t.Fatalf("unexpected copied file content: %q", string(got))
	}

	// 2. Single file copy into an existing directory -> <dir>\<basename>.
	existingDir := filepath.Join(dstRoot, "indir")
	_ = os.MkdirAll(existingDir, 0o755)
	files, bytes, display, err = copyHostToHost(context.Background(), singleSrc, fi, existingDir, `C:\indir`)
	if err != nil || files != 1 || bytes != 10 || display != `C:\indir\hello.txt` {
		t.Fatalf("file-into-dir copy failed: files=%d bytes=%d display=%q err=%v", files, bytes, display, err)
	}
	got, _ = os.ReadFile(filepath.Join(existingDir, "hello.txt"))
	if string(got) != "HELLO_FILE" {
		t.Fatalf("unexpected file-into-dir content: %q", string(got))
	}

	// 3. Recursive directory copy.
	dirSrc := filepath.Join(srcRoot, "proj")
	_ = os.MkdirAll(filepath.Join(dirSrc, "sub", "deep"), 0o755)
	_ = os.WriteFile(filepath.Join(dirSrc, "root.txt"), []byte("ROOT"), 0o644)
	_ = os.WriteFile(filepath.Join(dirSrc, "sub", "deep", "leaf.txt"), []byte("LEAF_DATA"), 0o644)
	dirInfo, _ := os.Stat(dirSrc)
	dirDst := filepath.Join(dstRoot, "proj_copy")
	files, bytes, display, err = copyHostToHost(context.Background(), dirSrc, dirInfo, dirDst, `C:\proj_copy`)
	if err != nil || files != 2 || bytes != 13 || display != `C:\proj_copy` {
		t.Fatalf("dir copy failed: files=%d bytes=%d display=%q err=%v", files, bytes, display, err)
	}
	gotLeaf, _ := os.ReadFile(filepath.Join(dirDst, "sub", "deep", "leaf.txt"))
	if string(gotLeaf) != "LEAF_DATA" {
		t.Fatalf("unexpected leaf content: %q", string(gotLeaf))
	}
}
