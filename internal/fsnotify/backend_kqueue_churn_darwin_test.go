//go:build darwin

package fsnotify

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The original FD regression closes a static watch set. This additionally
// closes watchers while their reader is registering and removing new files,
// which is the unsafe Close/readEvents interleaving in fsnotify #788.
func TestKqueueCloseDuringFileChurn(t *testing.T) {
	// FD counts cover this process, so this test intentionally is not parallel.
	root := t.TempDir()
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("static-%d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Warm the runtime poller before taking a process-wide baseline.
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
	count := func() int {
		t.Helper()
		entries, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	baseline := count()
	stop, churned := make(chan struct{}), make(chan error, 1)
	var stopOnce sync.Once
	stopChurn := func() { stopOnce.Do(func() { close(stop) }) }
	var waitOnce sync.Once
	waitChurn := func() {
		waitOnce.Do(func() {
			stopChurn()
			select {
			case err := <-churned:
				if err != nil {
					t.Errorf("file churn: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Error("file churn did not stop")
			}
		})
	}
	t.Cleanup(waitChurn)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				churned <- nil
				return
			default:
			}
			path := filepath.Join(root, fmt.Sprintf("changing-%d", i%8))
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				churned <- err
				return
			}
			if err := os.Rename(path, path+"-renamed"); err != nil {
				churned <- err
				return
			}
			if err := os.Remove(path + "-renamed"); err != nil {
				churned <- err
				return
			}
		}
	}()

	for cycle := range 50 {
		watcher, err := NewWatcher()
		if err != nil {
			t.Fatal(err)
		}
		// Drain both channels until Close has completed; this lets the reader
		// keep mutating its watch set right up to the concurrent shutdown.
		observed := make(chan struct{}, 1)
		consumed := make(chan error, 1)
		go func() {
			events, errs := watcher.Events, watcher.Errors
			var firstErr error
			for events != nil || errs != nil {
				select {
				case _, ok := <-events:
					if !ok {
						events = nil
					} else {
						select {
						case observed <- struct{}{}:
						default:
						}
					}
				case err, ok := <-errs:
					if !ok {
						errs = nil
					} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrClosed) && firstErr == nil {
						firstErr = err
					}
				}
			}
			consumed <- firstErr
		}()
		// Directory entries can disappear between ReadDir and Info. Retry
		// only that expected race, and never spin indefinitely on Add errors.
		registrationDeadline := time.Now().Add(3 * time.Second)
		for {
			err = watcher.Add(root)
			if err == nil {
				break
			}
			if !errors.Is(err, os.ErrNotExist) || time.Now().After(registrationDeadline) {
				lifecycleClose(t, watcher)
				t.Fatalf("cycle %d: register watcher: %v", cycle, err)
			}
		}
		select {
		case <-observed:
		case <-time.After(3 * time.Second):
			lifecycleClose(t, watcher)
			t.Fatalf("cycle %d: the watcher observed no file activity", cycle)
		}
		lifecycleClose(t, watcher)
		select {
		case err := <-consumed:
			if err != nil {
				t.Fatalf("cycle %d: unexpected watcher error: %v", cycle, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("cycle %d: watcher channels did not close", cycle)
		}
	}
	waitChurn()
	after := count()
	t.Logf("50 watcher cycles with file churn: baseline=%d after=%d", baseline, after)
	if after > baseline+4 {
		t.Fatalf("watcher leaked file descriptors during file churn: baseline=%d after=%d", baseline, after)
	}
}
