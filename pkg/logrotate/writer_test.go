package logrotate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingWriter(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "service.log")

	// Max 64 bytes per file, retain 2 backups (.1 and .2).
	w, err := New(logPath, 64, 2)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()

	// Write 4 chunks of 40 bytes each -> triggers 3 rotations; .1 and .2 exist, .3 must NOT exist.
	for i := 1; i <= 4; i++ {
		line := strings.Repeat(string(rune('A'+i-1)), 39) + "\n"
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cur, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read active log: %v", err)
	}
	if !bytes.HasPrefix(cur, []byte("DDDD")) {
		t.Fatalf("expected active log to hold chunk 4 (DDDD...), got %q", string(cur))
	}

	b1, err := os.ReadFile(logPath + ".1")
	if err != nil || !bytes.HasPrefix(b1, []byte("CCCC")) {
		t.Fatalf("expected .1 backup to hold chunk 3 (CCCC...), got %q err=%v", string(b1), err)
	}
	b2, err := os.ReadFile(logPath + ".2")
	if err != nil || !bytes.HasPrefix(b2, []byte("BBBB")) {
		t.Fatalf("expected .2 backup to hold chunk 2 (BBBB...), got %q err=%v", string(b2), err)
	}
	if _, err := os.Stat(logPath + ".3"); !os.IsNotExist(err) {
		t.Fatalf("expected .3 backup to be pruned (MaxBackups=2), stat err=%v", err)
	}
}
