package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/fredgnr/gopls-mcp-proxy/internal/backend"
	"github.com/fredgnr/gopls-mcp-proxy/internal/wire"
	"github.com/fredgnr/gopls-mcp-proxy/internal/workspace"
)

// ProjectConfig opts into the project_dir tool-argument extension. Open must
// prepare an unstarted backend and tracker, keeping the executable locator and
// environment fixed. The relay alone owns process and watcher lifetimes.
type ProjectConfig struct {
	DefaultDir string
	Open       func(string) (Tracker, *backend.Factory, error)
}

func (c *ProjectConfig) validate() error {
	if !filepath.IsAbs(c.DefaultDir) || c.Open == nil {
		return errors.New("project routing requires an absolute default directory and project opener")
	}
	return nil
}

type preparedProject struct {
	tracker Tracker
	factory *backend.Factory
}

type watchEvent struct {
	sequence uint64
	reason   string
}

func (r *relay) startWatcher() {
	r.watchSequence++
	r.watchPending = !r.cfg.DisableWatcher
	r.cancelWatcher()
	r.advanceWatcher()
}

// Retain the first cancellation deadline until this actual watcher exits.
// Replacing a pending project must neither lose the barrier nor extend it.
func (r *relay) cancelWatcher() {
	if r.watchCancel == nil || !r.watchStopAt.IsZero() {
		return
	}
	r.watchStopAt = time.Now()
	r.watchCancel()
}

// advanceWatcher never waits in the relay goroutine. At most one Watch call
// owns descriptors; repeated selections replace the pending target (r.tracker)
// while keeping the previous call's completion barrier. Returning true holds
// scans and backend starts until the retired watcher has released its FDs.
func (r *relay) advanceWatcher() bool {
	if r.watchDone != nil {
		select {
		case <-r.watchDone:
			r.watchCancel = nil
			r.watchDone = nil
			r.watchStopAt = time.Time{}
		default:
			if r.watchStopAt.IsZero() {
				return false
			}
			if time.Since(r.watchStopAt) >= r.cfg.CleanupTimeout {
				r.fatal = errors.New("watcher cleanup timeout")
			}
			return true
		}
	}
	if !r.watchPending || r.ctx.Err() != nil || r.phase == "closing" || r.fatal != nil {
		return false
	}
	r.watchPending = false
	ctx, cancel := context.WithCancel(r.ctx)
	r.watchCancel = cancel
	done := make(chan struct{})
	r.watchDone = done
	sequence, tracker := r.watchSequence, r.tracker
	go func() {
		defer close(done)
		defer cancel()
		if ctx.Err() != nil {
			return
		}
		tracker.Watch(ctx, func(reason string) {
			// Retirement must interrupt a callback blocked on a full relay
			// queue, without waiting for the whole connection to be cancelled.
			select {
			case r.events <- watchEvent{sequence, reason}:
			case <-ctx.Done():
			}
		})
	}()
	return false
}

// finishWatcher is used only after the event loop exits. It shares a retirement
// deadline already in progress rather than granting a second cleanup budget.
func (r *relay) finishWatcher() error {
	r.watchPending = false
	r.cancelWatcher()
	if r.watchDone == nil {
		return nil
	}
	select {
	case <-r.watchDone:
		return nil
	default:
	}
	remaining := time.Until(r.watchStopAt.Add(r.cfg.CleanupTimeout))
	if remaining <= 0 {
		return errors.New("watcher cleanup timeout")
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-r.watchDone:
		return nil
	case <-timer.C:
		return errors.New("watcher cleanup timeout")
	}
}

func (r *relay) watched(e watchEvent) {
	if e.sequence != r.watchSequence {
		return
	}
	r.lastEvent = time.Now()
	r.poll = true
	if r.proc != nil && r.tracker.Epoch() != r.snapshot.Epoch {
		r.invalidate(e.reason)
	}
}

// advanceProject runs only at a quiet call boundary, or after the old process
// has been completely reaped. It validates a queued selection before retiring
// a healthy process, and rechecks the queue after cancellation/expiry.
func (r *relay) advanceProject() bool {
	if r.cfg.Projects == nil || len(r.queue) == 0 {
		return false
	}
	q := r.queue[0]
	if !q.isToolCall() || q.projectDir == r.projectDir {
		return false
	}
	if r.scanning || (r.proc != nil && !r.callBoundaryIdle()) {
		// Existing work still needs polling and freshness checks while the
		// different-project request waits. canDispatch holds that request.
		return false
	}
	if !r.recovery.IsPristine() {
		blockers := r.recovery.SuspendBlockers()
		for _, rec := range r.pending {
			// Cancelled subscriptions stay in pending for late messages, but
			// no longer pin the project after cancellation has been written.
			if rec.long && !rec.cancelled {
				blockers = append(blockers, "active_subscription")
				break
			}
		}
		if len(blockers) != 0 {
			r.rejectProject(q, "project_switch_blocked", errors.New(strings.Join(blockers, ", ")))
			return true
		}
	}
	if q.project == nil {
		dir := q.projectDir
		if dir == "" {
			dir = r.cfg.Projects.DefaultDir
		}
		tracker, factory, err := r.cfg.Projects.Open(dir)
		if err != nil {
			r.rejectProject(q, "invalid_project_dir", err)
			return true
		}
		if tracker == nil || factory == nil {
			r.rejectProject(q, "invalid_project_dir", errors.New("project opener returned no tracker or backend"))
			return true
		}
		q.project = &preparedProject{tracker, factory}
	}
	if r.proc != nil {
		r.invalidate("project_changed")
		return true
	}
	// Neither scans nor watcher callbacks from the previous project may update
	// the new checkpoint. Every callback carries the scope in which it began.
	r.cancelScan()
	r.tracker, r.factory = q.project.tracker, q.project.factory
	r.projectDir = q.projectDir
	q.project = nil
	r.snapshot, r.candidate = workspace.Snapshot{}, workspace.Snapshot{}
	r.startWatcher()
	r.poll = true
	r.cfg.Logger.Info("project selected", "project_dir", r.projectDir, "default_project", r.cfg.Projects.DefaultDir)
	return !r.watchStopAt.IsZero() || r.fatal != nil
}

func (r *relay) rejectProject(q *queued, reason string, err error) {
	for _, rec := range q.records {
		if !rec.cancelled {
			r.finish(rec, r.projectError(rec, reason, err), false)
			rec.cancelled = true
		}
	}
	r.pruneQueue()
}

func (r *relay) projectError(rec *record, reason string, err error) []byte {
	raw := r.proxyError(rec, reason)
	if err == nil {
		return raw
	}
	detail, _ := json.Marshal(fmt.Sprintf("gopls-mcp-proxy: %s: %v", reason, err))
	if updated, replaceErr := wire.Replace(raw, detail, "error", "message"); replaceErr == nil {
		return updated
	}
	return raw
}
