//go:build freebsd || openbsd || netbsd || dragonfly || darwin

package fsnotify

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestKqueueCloseWaitsForOperations holds the operation lock to model an Add
// or Remove that has not yet transferred its descriptor ownership. Both the
// first and a concurrent Close must wait until the reader has drained it.
func TestKqueueCloseWaitsForOperations(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := lifecycleWatcher(t, root)
	kq := w.b.(*kqueue)
	kq.opMu.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(kq.opMu.Unlock) }
	t.Cleanup(unlock)

	fds := []int{kq.kq, kq.closepipe[0], kq.closepipe[1]}
	kq.watches.mu.RLock()
	for fd := range kq.watches.wd {
		fds = append(fds, fd)
	}
	kq.watches.mu.RUnlock()
	closed := make(chan error, 2)
	go func() { closed <- w.Close() }()
	select {
	case <-kq.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not signal the reader")
	}
	started := make(chan struct{})
	go func() {
		close(started)
		closed <- w.Close()
	}()
	<-started
	select {
	case err := <-closed:
		t.Fatalf("Close returned before the in-flight operation was released: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	for range 2 {
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Close did not finish after the operation was released")
		}
	}
	select {
	case <-kq.exited:
	default:
		t.Fatal("Close returned before the reader exited")
	}
	select {
	case _, ok := <-w.Events:
		if ok {
			t.Error("Events is still open after Close")
		}
	default:
		t.Error("Events is still open after Close")
	}
	select {
	case _, ok := <-w.Errors:
		if ok {
			t.Error("Errors is still open after Close")
		}
	default:
		t.Error("Errors is still open after Close")
	}
	for _, fd := range fds {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
			t.Errorf("descriptor %d is still open after Close: %v", fd, err)
		}
	}
	if err := w.Add(root); !errors.Is(err, ErrClosed) {
		t.Errorf("Add after Close: got %v, want ErrClosed", err)
	}
}

// A reader blocked on an event send can observe done and exit before the
// first Close reaches close(writePipe). Hold the signal operation at that
// boundary, with reader cleanup already complete, to verify that another
// Close still waits for the write end. No production test hook is needed.
func TestKqueueCloseWaitsForSignalCompletion(t *testing.T) {
	var pipe [2]int
	if err := unix.Pipe(pipe[:]); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pipe[0])
	kq := &kqueue{
		shared:    newShared(make(chan Event), make(chan error)),
		closepipe: pipe,
		exited:    make(chan struct{}),
	}
	close(kq.exited) // Model the reader having already completed its cleanup.
	signalling, release, signalled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	go func() {
		kq.closeOnce.Do(func() {
			kq.shared.close()
			close(signalling)
			<-release
			unix.Close(pipe[1])
		})
		close(signalled)
	}()
	t.Cleanup(func() {
		unblock()
		select {
		case <-signalled:
		case <-time.After(5 * time.Second):
			t.Error("the first Close signal did not finish")
		}
	})
	select {
	case <-signalling:
	case <-time.After(5 * time.Second):
		t.Fatal("the first Close did not begin signalling")
	}
	if _, err := unix.FcntlInt(uintptr(pipe[1]), unix.F_GETFD, 0); err != nil {
		t.Fatalf("the pending signal's write end was already closed: %v", err)
	}
	returned := make(chan error, 1)
	go func() { returned <- kq.Close() }()
	select {
	case err := <-returned:
		t.Fatalf("Close returned before the first signal operation completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the first signal completed")
	}
	if _, err := unix.FcntlInt(uintptr(pipe[1]), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("Close returned with the wake-pipe write end still open: %v", err)
	}
}

// Removing a directory must release its internal child watches without
// recursively acquiring the public Remove operation lock.
func TestKqueueRemoveDirectoryDoesNotDeadlock(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := lifecycleWatcher(t, root)
	removed := make(chan error, 1)
	go func() { removed <- w.Remove(root) }()
	select {
	case err := <-removed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Remove(directory) deadlocked while removing internal children")
	}
	kq := w.b.(*kqueue)
	kq.watches.mu.RLock()
	remaining := len(kq.watches.wd)
	kq.watches.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("Remove(directory) left %d internal watch descriptors", remaining)
	}
}

// A failed EV_ADD of an existing watch must not close a descriptor still
// owned by the watch table. Use a closed queue to exercise the syscall error
// deterministically, without racing the real reader or relying on file churn.
func TestKqueueFailedRegistrationRetainsExistingDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(path, openMode, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unix.Close(fd)
		}
	}()
	kq := &kqueue{shared: newShared(make(chan Event), make(chan error)), kq: -1, watches: newWatches()}
	kq.watches.add(path, "", fd, false)
	kq.opMu.Lock()
	_, err = kq.addWatch(path, noteAllEvents, false)
	kq.opMu.Unlock()
	if err == nil {
		t.Fatal("registration on an invalid queue unexpectedly succeeded")
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		t.Fatalf("failed registration closed an existing watch descriptor: %v", err)
	}
	if info, ok := kq.watches.byPath(path); !ok || info.wd != fd {
		t.Fatal("failed registration lost the existing watch's owner")
	}
	kq.releaseWatches()
	released = true
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("final release did not close the retained descriptor: %v", err)
	}
}

func lifecycleWatcher(t *testing.T, path string) *Watcher {
	t.Helper()
	w, err := NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lifecycleClose(t, w) })
	if err := w.Add(path); err != nil {
		t.Fatal(err)
	}
	return w
}

// Keep a regression failure bounded even if a broken implementation deadlocks.
func lifecycleClose(t *testing.T, w *Watcher) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- w.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Close did not finish within five seconds")
	}
}
