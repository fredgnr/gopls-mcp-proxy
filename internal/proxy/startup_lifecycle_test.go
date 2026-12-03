package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fredgnr/gopls-mcp-proxy/internal/backend"
)

type lifecycleFactory struct {
	start func(context.Context) (*backend.Process, error)
	close func(context.Context) error
}

func (f lifecycleFactory) Start(ctx context.Context) (*backend.Process, error) {
	return f.start(ctx)
}
func (f lifecycleFactory) CloseContext(ctx context.Context) error { return f.close(ctx) }

type shutdownInput struct {
	request *strings.Reader
	closed  chan struct{}
	once    sync.Once
}

func (in *shutdownInput) Read(b []byte) (int, error) {
	if in.request != nil && in.request.Len() > 0 {
		return in.request.Read(b)
	}
	<-in.closed
	return 0, io.EOF
}

func pendingInput() *shutdownInput {
	return &shutdownInput{closed: make(chan struct{}), request: strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n")}
}
func (in *shutdownInput) Close() error {
	in.once.Do(func() { close(in.closed) })
	return nil
}

type discardOutput struct{ io.Writer }

func (discardOutput) Close() error { return nil }

func startupConfig() Config {
	cfg := DefaultConfig()
	cfg.DisableWatcher = true
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return cfg
}

func awaitRun(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not finish shutdown")
		return nil
	}
}

func TestRunAuditsUnpublishedProcessOnShutdown(t *testing.T) {
	for _, failAudit := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "failed_audit"}[failAudit], func(t *testing.T) {
			cat, err := exec.LookPath("cat")
			if err != nil {
				t.Skip("process cleanup test requires the Unix cat utility")
			}
			cfg := startupConfig()
			factory, err := backend.NewFactory(backend.Config{Executable: cat, Logger: cfg.Logger, Stderr: io.Discard, ShutdownTimeout: 20 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = factory.CloseContext(context.Background()) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			in := pendingInput()
			started := make(chan *backend.Process, 1)
			injected := errors.Join(backend.ErrCleanupFailed, errors.New("injected cleanup proof failure"))
			audits := 0
			f := lifecycleFactory{
				start: func(ctx context.Context) (*backend.Process, error) {
					p, err := factory.Start(ctx)
					started <- p
					// The relay has entered its defer and cannot receive the
					// candidate. This exercises the unpublished-result branch.
					<-in.closed
					return p, err
				},
				close: func(ctx context.Context) error {
					audits++
					if ctx.Err() != nil {
						return errors.New("audit inherited cancelled request context")
					}
					err := factory.CloseContext(ctx)
					if failAudit {
						return errors.Join(err, injected)
					}
					return err
				},
			}
			done := make(chan error, 1)
			go func() { done <- run(ctx, cfg, &routerTracker{}, f, in, discardOutput{io.Discard}) }()
			var p *backend.Process
			select {
			case p = <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("backend did not start")
			}
			cancel()
			err = awaitRun(t, done)
			if p == nil || audits != 1 || (err != nil) != failAudit || errors.Is(err, injected) != failAudit {
				t.Fatalf("final audit: process=%v audits=%d err=%v", p, audits, err)
			}
			select {
			case <-p.Done:
			default:
				t.Fatal("Run returned before unpublished process Wait")
			}
		})
	}
}

func TestRunDormantExitStillAuditsFactory(t *testing.T) {
	cfg := startupConfig()
	cfg.RefreshMode, cfg.BackendLifecycle = RefreshPerCall, BackendOnDemand
	injected := errors.Join(backend.ErrCleanupFailed, errors.New("unpublished startup cleanup failed"))
	f := lifecycleFactory{
		start: func(context.Context) (*backend.Process, error) {
			t.Error("dormant relay started a backend without demand")
			return nil, errors.New("unexpected start")
		},
		close: func(context.Context) error { return injected },
	}
	err := run(context.Background(), cfg, &routerTracker{}, f, io.NopCloser(strings.NewReader("")), discardOutput{io.Discard})
	if !errors.Is(err, injected) {
		t.Fatalf("dormant exit lost factory cleanup failure: %v", err)
	}
}

func TestRunStartupJoinTimeoutCannotReportSuccess(t *testing.T) {
	cfg := startupConfig()
	cfg.CleanupTimeout = 30 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f := lifecycleFactory{
		start: func(ctx context.Context) (*backend.Process, error) {
			defer close(finished)
			close(entered)
			<-release
			return nil, ctx.Err()
		},
		close: func(context.Context) error { return nil },
	}
	t.Cleanup(func() {
		close(release)
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Error("startup did not finish after release")
		}
	})
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cfg, &routerTracker{}, f, pendingInput(), discardOutput{io.Discard})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not begin")
	}
	cancel()
	if err := awaitRun(t, done); !errors.Is(err, backend.ErrCleanupFailed) {
		t.Fatalf("unjoined startup authorized successful exit: %v", err)
	}
}

func TestStartupCleanupFailureCannotEnterDormancyOrRetry(t *testing.T) {
	for _, mode := range []string{"resident", "abandoned", "no_demand", "successor"} {
		t.Run(mode, func(t *testing.T) {
			r := lifecycleRelay(t)
			r.proc = nil
			r.phase = "starting"
			r.abandonedStart = mode == "abandoned" || mode == "successor"
			if mode == "resident" {
				r.cfg.BackendLifecycle = BackendResident
			}
			if mode == "successor" {
				r.fromFront([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call"}`))
			}
			injected := errors.Join(context.Canceled, backend.ErrCleanupFailed, errors.New("Wait unconfirmed"))
			r.started(startDone{err: injected})
			if !errors.Is(r.fatal, injected) || r.phase != "starting" || !r.retryAt.IsZero() {
				t.Fatalf("cleanup failure was discarded: fatal=%v phase=%s retry=%v", r.fatal, r.phase, r.retryAt)
			}
			routerEmpty(t, r.front)
		})
	}
}

func TestOrdinaryCancelledStartupStillBecomesDormant(t *testing.T) {
	r := lifecycleRelay(t)
	r.proc = nil
	r.phase = "starting"
	r.abandonedStart = true
	r.started(startDone{err: context.Canceled})
	if r.fatal != nil || r.phase != "idle" {
		t.Fatalf("ordinary cancellation became fatal: %v, %s", r.fatal, r.phase)
	}
}
