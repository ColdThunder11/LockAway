package logrotate

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	// DefaultMaxSizeBytes is the default single log file size cap before rotation (10 MiB).
	DefaultMaxSizeBytes int64 = 10 * 1024 * 1024
	// DefaultMaxBackups is the default number of rotated backup files retained (.1, .2, .3).
	DefaultMaxBackups = 3
)

// Writer is a concurrency-safe io.WriteCloser that automatically rotates its target log file
// once its size exceeds MaxSizeBytes, keeping up to MaxBackups historical files (<path>.1 .. <path>.N).
type Writer struct {
	path         string
	maxSizeBytes int64
	maxBackups   int

	mu   sync.Mutex
	file *os.File
	size int64
}

// New opens (or creates) a size-rotating log writer at path.
// If maxSizeBytes <= 0, DefaultMaxSizeBytes (10 MiB) is used.
// If maxBackups < 0, DefaultMaxBackups (3) is used (0 truncates in place without keeping backups).
func New(path string, maxSizeBytes int64, maxBackups int) (*Writer, error) {
	if maxSizeBytes <= 0 {
		maxSizeBytes = DefaultMaxSizeBytes
	}
	if maxBackups < 0 {
		maxBackups = DefaultMaxBackups
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve log path %q: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	w := &Writer{
		path:         absPath,
		maxSizeBytes: maxSizeBytes,
		maxBackups:   maxBackups,
	}
	if err := w.openExistingOrNewLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

// Write appends p to the active log file, rotating first if writing p would exceed MaxSizeBytes.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(p) == 0 {
		return 0, nil
	}
	if w.file == nil {
		if err := w.openExistingOrNewLocked(); err != nil {
			return 0, err
		}
	}
	if w.size > 0 && w.size+int64(len(p)) > w.maxSizeBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// Close flushes and closes the underlying log file handle.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *Writer) openExistingOrNewLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open log file %q: %w", w.path, err)
	}
	var size int64
	if st, sErr := f.Stat(); sErr == nil {
		size = st.Size()
	}
	w.file = f
	w.size = size
	return nil
}

func (w *Writer) rotateLocked() error {
	// Close handle before renaming (required on Windows).
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}

	if w.maxBackups == 0 {
		f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return fmt.Errorf("truncate log file %q: %w", w.path, err)
		}
		w.file = f
		w.size = 0
		return nil
	}

	oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
	_ = os.Remove(oldest)

	for i := w.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)
		if _, err := os.Stat(src); err == nil {
			_ = os.Remove(dst)
			_ = os.Rename(src, dst)
		}
	}

	firstBackup := fmt.Sprintf("%s.1", w.path)
	_ = os.Remove(firstBackup)
	if err := os.Rename(w.path, firstBackup); err != nil && !os.IsNotExist(err) {
		// Reopen in append mode if rename failed unexpectedly so logging doesn't break.
		_ = w.openExistingOrNewLocked()
		return fmt.Errorf("rotate log file %q -> %q: %w", w.path, firstBackup, err)
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create rotated log file %q: %w", w.path, err)
	}
	w.file = f
	w.size = 0
	return nil
}
