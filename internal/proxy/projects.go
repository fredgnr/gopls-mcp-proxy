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
	if r.watchCancel != nil {
		r.watchCancel()
		r.watchCancel = nil
	}
	r.watchSequence++
	if r.cfg.DisableWatcher {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.watchCancel = cancel
	sequence, tracker := r.watchSequence, r.tracker
	go tracker.Watch(ctx, func(reason string) { r.emit(watchEvent{sequence, reason}) })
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
	if r.watchCancel != nil {
		r.watchCancel()
	}
	r.tracker, r.factory = q.project.tracker, q.project.factory
	r.projectDir = q.projectDir
	q.project = nil
	r.snapshot, r.candidate = workspace.Snapshot{}, workspace.Snapshot{}
	r.startWatcher()
	r.poll = true
	r.cfg.Logger.Info("project selected", "project_dir", r.projectDir, "default_project", r.cfg.Projects.DefaultDir)
	return false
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
