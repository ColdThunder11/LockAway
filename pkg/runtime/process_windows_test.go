//go:build windows

package runtime

import (
	"fmt"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestSyncLogBufferClear(t *testing.T) {
	b := newSyncLogBuffer(1024)
	_, _ = b.Write([]byte("hello world"))
	chunk, next, total, trunc := b.ReadFrom(0)
	if chunk != "hello world" || next != 11 || total != 11 || trunc {
		t.Fatalf("unexpected read before clear: chunk=%q next=%d total=%d trunc=%v", chunk, next, total, trunc)
	}

	b.Clear()
	chunk, next, total, trunc = b.ReadFrom(0)
	if chunk != "" || next != 11 || total != 11 || !trunc {
		t.Fatalf("unexpected read after clear: chunk=%q next=%d total=%d trunc=%v", chunk, next, total, trunc)
	}
	if b.buf != nil {
		t.Fatal("expected underlying slice to be released (nil) after Clear()")
	}
}

func TestPruneExitedProcesses(t *testing.T) {
	c := &hcsContainer{
		bgProcs:                make(map[string]*managedProcess),
		maxRetainedExitedProcs: 3,
		exitedProcLogTTL:       5 * time.Minute,
	}

	now := time.Now().UTC()
	addExited := func(id string, age time.Duration, streamers int) *managedProcess {
		fin := now.Add(-age)
		out := newSyncLogBuffer(1024)
		_, _ = out.Write([]byte("stdout-" + id))
		errBuf := newSyncLogBuffer(1024)
		_, _ = errBuf.Write([]byte("stderr-" + id))
		mp := &managedProcess{
			id:              id,
			status:          types.ProcessExited,
			finishedAt:      &fin,
			stdout:          out,
			stderr:          errBuf,
			activeStreamers: streamers,
		}
		c.bgProcs[id] = mp
		return mp
	}

	// 1 running process (must never be evicted or cleared).
	runOut := newSyncLogBuffer(1024)
	_, _ = runOut.Write([]byte("still-running"))
	c.bgProcs["running"] = &managedProcess{
		id:     "running",
		status: types.ProcessRunning,
		stdout: runOut,
		stderr: newSyncLogBuffer(1024),
	}

	// 1 exited process currently being streamed (must never be evicted or cleared).
	streamed := addExited("exited-streamed", 20*time.Minute, 1)

	// 5 normal exited processes of varying ages (oldest 2 must be evicted; oldest retained beyond TTL must have logs cleared).
	pOldest1 := addExited("exited-1", 30*time.Minute, 0)
	pOldest2 := addExited("exited-2", 25*time.Minute, 0)
	pExpiredRetained := addExited("exited-3", 10*time.Minute, 0)
	pFresh1 := addExited("exited-4", 2*time.Minute, 0)
	pFresh2 := addExited("exited-5", 1*time.Minute, 0)

	c.mu.Lock()
	c.pruneExitedProcessesLocked(now)
	c.mu.Unlock()

	if _, ok := c.bgProcs["running"]; !ok {
		t.Fatal("running process was unexpectedly evicted")
	}
	if _, ok := c.bgProcs["exited-streamed"]; !ok {
		t.Fatal("actively streamed exited process was unexpectedly evicted")
	}
	if chunk, _, _, _ := streamed.stdout.ReadFrom(0); chunk == "" {
		t.Fatal("actively streamed process log buffer was unexpectedly cleared")
	}

	for _, evictedID := range []string{pOldest1.id, pOldest2.id} {
		if _, ok := c.bgProcs[evictedID]; ok {
			t.Fatalf("expected oldest exited process %s to be evicted", evictedID)
		}
	}
	if _, ok := c.bgProcs[pExpiredRetained.id]; !ok {
		t.Fatalf("expected %s to be retained within maxRetainedExitedProcs=3", pExpiredRetained.id)
	}
	if chunk, _, _, trunc := pExpiredRetained.stdout.ReadFrom(0); chunk != "" || !trunc {
		t.Fatalf("expected expired retained process %s logs to be cleared, got chunk=%q trunc=%v", pExpiredRetained.id, chunk, trunc)
	}
	for _, fresh := range []*managedProcess{pFresh1, pFresh2} {
		if _, ok := c.bgProcs[fresh.id]; !ok {
			t.Fatalf("expected fresh exited process %s to be retained", fresh.id)
		}
		if chunk, _, _, _ := fresh.stdout.ReadFrom(0); chunk != fmt.Sprintf("stdout-%s", fresh.id) {
			t.Fatalf("expected fresh exited process %s logs intact, got %q", fresh.id, chunk)
		}
	}
}
