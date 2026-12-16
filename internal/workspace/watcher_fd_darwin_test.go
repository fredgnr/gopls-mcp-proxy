//go:build darwin

package workspace

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// The dependency's lifecycle tests check synchronized shutdown directly.
// This integration test checks that Tracker cancellation is safe while a real
// kqueue reader is active, and that successor watchers and unrelated pipes keep
// working. Every phase has a handshake and a deadline; there is no Add retry loop.
func TestWatcherCloseDuringFileChurnPreservesDescriptors(t *testing.T) {
	// FD counts are process-wide. Do not run this test in parallel.
	base := canonicalTempDir(t)
	oldRoot, nextRoot := filepath.Join(base, "old"), filepath.Join(base, "next")
	for _, root := range []string{oldRoot, nextRoot} {
		write(t, filepath.Join(root, "go.mod"), "module example.com/fdchurn\n\ngo 1.25.0\n")
		write(t, filepath.Join(root, "main.go"), "package fdchurn\n")
		for i := 0; i < 128; i++ {
			write(t, filepath.Join(root, "local", fmt.Sprintf("data-%03d.dat", i)), "")
		}
	}
	// Warm the runtime's process-wide poller before comparing FD counts.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	_ = w.Close()
	baseline := openDescriptorCount(t)
	for cycle := 1; cycle <= 6; cycle++ {
		if !t.Run(fmt.Sprintf("cycle_%d", cycle), func(t *testing.T) {
			watcherChurnCycle(t, oldRoot, nextRoot, cycle)
		}) {
			return
		}
		after := 0
		waitFDCondition(t, "closed trackers to release descriptors", func() bool {
			after = openDescriptorCount(t)
			return after <= baseline+8
		})
		t.Logf("cycle=%d baseline=%d after_close=%d", cycle, baseline, after)
	}
}

type fdTestWatcher struct {
	tr          *Tracker
	directories []string
	cancel      context.CancelFunc
	done        chan struct{}
	events      atomic.Uint64
	errors      atomic.Uint64
}

func startFDTestWatcher(t *testing.T, root string) *fdTestWatcher {
	t.Helper()
	tr := tracker(t, Config{Workspace: root, Include: []string{"*.go", "go.mod"}, WorkFile: "off"})
	snapshot := scan(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	w := &fdTestWatcher{tr: tr, directories: snapshot.watchDirectories, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tr.Watch(ctx, func(reason string) {
			if reason == "filesystem_event" {
				w.events.Add(1)
			} else if reason != "filesystem_metadata" {
				w.errors.Add(1)
			}
		})
	}()
	return w
}

func (w *fdTestWatcher) waitReady(t *testing.T) {
	t.Helper()
	waitFDCondition(t, "watch registration", func() bool {
		w.tr.mu.Lock()
		defer w.tr.mu.Unlock()
		if len(w.tr.failed) != 0 {
			t.Fatalf("watch registration failed: %v", keys(w.tr.failed))
		}
		if w.tr.watcher == nil {
			return false
		}
		watched := w.tr.watcher.WatchList()
		for _, dir := range w.directories {
			if !slices.Contains(watched, dir) {
				return false
			}
		}
		return true
	})
}

func (w *fdTestWatcher) waitStopped(t *testing.T) {
	t.Helper()
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Error("watcher did not stop within five seconds")
	}
}

func (w *fdTestWatcher) checkEvent(t *testing.T, root string, cycle int) {
	t.Helper()
	before := w.events.Load()
	write(t, filepath.Join(root, "main.go"), fmt.Sprintf("package fdchurn\n// cycle %d\n", cycle))
	waitFDCondition(t, "filesystem event from the active watcher", func() bool {
		return w.events.Load() > before
	})
	if failures := w.errors.Load(); failures != 0 {
		t.Fatalf("watcher reported %d registration, close, or event errors", failures)
	}
}

type fdFileChurn struct {
	created chan struct{}
	release chan struct{}
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
	cycles  atomic.Uint64
	err     error // Read only after done closes.
}

func startFDFileChurn(root string) *fdFileChurn {
	c := &fdFileChurn{created: make(chan struct{}), release: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		source, renamed := filepath.Join(root, "churn-source.dat"), filepath.Join(root, "churn-renamed.dat")
		defer os.Remove(source)
		defer os.Remove(renamed)
		if c.err = os.WriteFile(source, []byte("excluded file\n"), 0600); c.err != nil {
			return
		}
		close(c.created)
		deadline := time.NewTimer(15 * time.Second)
		defer deadline.Stop()
		select {
		case <-c.release:
		case <-c.stop:
			return
		case <-deadline.C:
			c.err = fmt.Errorf("file churn registration handshake timed out")
			return
		}
		for {
			if c.err = os.Rename(source, renamed); c.err != nil {
				return
			}
			if c.err = os.Remove(renamed); c.err != nil {
				return
			}
			c.cycles.Add(1)
			select {
			case <-c.stop:
				return
			case <-deadline.C:
				c.err = fmt.Errorf("file churn exceeded its fifteen-second budget")
				return
			case <-time.After(time.Millisecond):
			}
			if c.err = os.WriteFile(source, []byte("excluded file\n"), 0600); c.err != nil {
				return
			}
		}
	}()
	return c
}

func (c *fdFileChurn) stopAndWait(t *testing.T) {
	t.Helper()
	c.once.Do(func() { close(c.stop) })
	select {
	case <-c.done:
		if c.err != nil {
			t.Errorf("file churn: %v", c.err)
		}
	case <-time.After(5 * time.Second):
		t.Error("file churn did not stop within five seconds")
	}
}

func watcherChurnCycle(t *testing.T, oldRoot, nextRoot string, cycle int) {
	t.Helper()
	var old, next *fdTestWatcher
	var churn *fdFileChurn
	var guards [][2]*os.File
	t.Cleanup(func() {
		// Stop all users before closing guard FDs, including on failed assertions.
		if churn != nil {
			churn.stopAndWait(t)
		}
		for _, watcher := range []*fdTestWatcher{old, next} {
			if watcher != nil {
				watcher.waitStopped(t)
			}
		}
		for _, guard := range guards {
			_ = guard[0].Close()
			_ = guard[1].Close()
		}
	})
	old = startFDTestWatcher(t, oldRoot)
	old.waitReady(t)
	old.checkEvent(t, oldRoot, cycle)
	churn = startFDFileChurn(filepath.Join(oldRoot, "local"))
	select {
	case <-churn.created:
	case <-churn.done:
		t.Fatalf("file churn stopped before creation: %v", churn.err)
	case <-time.After(5 * time.Second):
		t.Fatal("file churn did not create the initial file")
	}
	// The writer has closed the file and is paused. Match the descriptor's
	// inode, so a temporary directory-enumeration FD cannot satisfy the probe.
	waitFDCondition(t, "the first excluded file to acquire a watch FD", func() bool {
		return hasOpenFileDescriptor(t, filepath.Join(oldRoot, "local", "churn-source.dat"))
	})
	close(churn.release)
	waitFDCondition(t, "the first create/rename/remove cycle", func() bool { return churn.cycles.Load() > 0 })
	old.cancel()
	// These fresh descriptors may reuse numbers released by the old watcher.
	for range 16 {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		guards = append(guards, [2]*os.File{r, w})
	}
	next = startFDTestWatcher(t, nextRoot)
	next.waitReady(t)
	old.waitStopped(t)
	churn.stopAndWait(t)
	for i, guard := range guards {
		if err := guard[0].SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		want := []byte{byte(cycle), byte(i), 0x5a}
		if n, err := guard[1].Write(want); err != nil || n != len(want) {
			t.Fatalf("guard pipe %d was damaged during watcher close: write=%d err=%v", i, n, err)
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(guard[0], got); err != nil || !slices.Equal(got, want) {
			t.Fatalf("guard pipe %d was damaged during watcher close: got=%v err=%v", i, got, err)
		}
	}
	next.checkEvent(t, nextRoot, cycle)
	if failures := old.errors.Load(); failures != 0 {
		t.Fatalf("old watcher reported %d errors during file churn", failures)
	}
	t.Logf("cycle=%d churn_cycles=%d guard_pipes=%d successor_event=observed", cycle, churn.cycles.Load(), len(guards))
}

func hasOpenFileDescriptor(t *testing.T, path string) bool {
	t.Helper()
	var want unix.Stat_t
	if err := unix.Stat(path, &want); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		var got unix.Stat_t
		if err := unix.Fstat(fd, &got); err == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			return true
		}
	}
	return false
}

func waitFDCondition(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", description)
		case <-ticker.C:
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
