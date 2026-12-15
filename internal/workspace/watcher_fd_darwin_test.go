//go:build darwin

package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// kqueue opens descriptors for directory children even when Include omits
// those files. Closing each tracker must release them so project switches do
// not accumulate descriptors; fsnotify v1.9.0 left them open after Watch returned.
func TestWatcherCloseReleasesFileDescriptors(t *testing.T) {
	// Process-wide FD counts require this test to stay non-parallel.
	const files = 128
	const allowance = 8 // Allow a few persistent Go runtime descriptors, not a watch set.
	root := filepath.Join(canonicalTempDir(t), "project")
	write(t, filepath.Join(root, "go.mod"), "module example.com/fdtest\n\ngo 1.25.0\n")
	write(t, filepath.Join(root, "main.go"), "package fdtest\n")
	for i := 0; i < files; i++ {
		write(t, filepath.Join(root, "local", fmt.Sprintf("data-%03d.dat", i)), "")
	}

	// Initialize Go's process-wide netpoller before measuring the baseline.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	baseline := openDescriptorCount(t)
	for cycle := 1; cycle <= 4; cycle++ {
		tr := tracker(t, Config{Workspace: root, Include: []string{"*.go", "go.mod"}, WorkFile: "off"})
		snapshot := scan(t, tr)
		active := watchDescriptorCount(t, tr, snapshot.watchDirectories)
		after := openDescriptorCount(t)
		// Close releases watch FDs synchronously, but its event reader may
		// still be closing the kqueue and wake pipe after Watch returns.
		deadline := time.Now().Add(2 * time.Second)
		for after > baseline+allowance && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			after = openDescriptorCount(t)
		}
		t.Logf("cycle=%d baseline=%d active=%d after_close=%d", cycle, baseline, active, after)
		if active < baseline+files {
			t.Fatalf("watcher did not open the expected data-file descriptors: baseline=%d active=%d files=%d", baseline, active, files)
		}
		if after > baseline+allowance {
			t.Fatalf("watcher leaked file descriptors after close: cycle=%d baseline=%d active=%d after_close=%d allowance=%d", cycle, baseline, active, after, allowance)
		}
	}
}

// /dev/fd enumerates this process's open descriptors on macOS. The temporary
// directory descriptor used by ReadDir is present in every sample equally.
func openDescriptorCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("enumerate open file descriptors: %v", err)
	}
	count := 0
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err == nil {
			count++
		}
	}
	return count
}

// Return the active FD count only after Watch has completed its deferred Close.
// Waiting for that goroutine prevents asynchronous shutdown from looking like
// a leak and ensures a failed assertion also cleans up the running watcher.
func watchDescriptorCount(t *testing.T, tr *Tracker, directories []string) int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tr.Watch(ctx, nil)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher did not stop after cancellation")
		}
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		tr.mu.Lock()
		failed := keys(tr.failed)
		ready := tr.watcher != nil
		if ready {
			watched := tr.watcher.WatchList()
			for _, dir := range directories {
				ready = ready && slices.Contains(watched, dir)
			}
		}
		tr.mu.Unlock()
		if len(failed) != 0 {
			t.Fatalf("watch registration failed: %v", failed)
		}
		if ready {
			return openDescriptorCount(t)
		}
		select {
		case <-done:
			t.Fatal("watcher stopped before registration")
		case <-deadline.C:
			t.Fatal("watch registration timeout")
		case <-ticker.C:
		}
	}
}
