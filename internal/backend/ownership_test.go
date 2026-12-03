package backend

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// Observe the real spawn before Start checks cancellation, without adding a
// production hook or replacing the OS process/Wait implementation.
type spawnObserver struct {
	slog.Handler
	observe func()
}

func (h spawnObserver) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "backend started" {
		h.observe()
	}
	return h.Handler.Handle(ctx, record)
}

func TestFactoryAuditsUnpublishedCancelledProcess(t *testing.T) {
	for _, failWait := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "failed_wait"}[failWait], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := helperConfig(t, "hang")
			cfg.CleanupTimeout = 100 * time.Millisecond
			var factory *Factory
			var owned *Process
			cfg.Logger = slog.New(spawnObserver{Handler: slog.NewTextHandler(io.Discard, nil), observe: func() {
				owned = factory.previous
				if failWait {
					// The real Wait still closes owned.Done. Only the cleanup
					// observer loses that proof; the real child is always killed.
					owned.done = make(chan struct{})
				}
				cancel()
			}})
			var err error
			factory, err = NewFactory(cfg)
			if err != nil {
				t.Fatal(err)
			}
			p, startErr := factory.Start(ctx)
			if p != nil || owned == nil || !errors.Is(startErr, context.Canceled) {
				t.Fatalf("cancelled spawn: returned=%v owned=%v err=%v", p, owned, startErr)
			}
			select {
			case <-owned.Done:
			case <-time.After(3 * time.Second):
				t.Fatal("unpublished real process did not exit")
			}
			for i := 0; i < 2; i++ {
				err = factory.CloseContext(context.Background())
				if errors.Is(err, ErrCleanupFailed) != failWait || (err != nil) != failWait {
					t.Fatalf("audit %d lost cleanup outcome: %v", i, err)
				}
			}
			if errors.Is(startErr, ErrCleanupFailed) != failWait {
				t.Fatalf("startup did not classify cleanup: %v", startErr)
			}
			if p, err := factory.Start(context.Background()); p != nil || err == nil {
				t.Fatalf("closed factory restarted: %v, %v", p, err)
			}
			if factory.previous != owned {
				t.Fatal("lost ownership after failed cleanup")
			}
		})
	}
}

func TestFactoryCloseCancelsAndJoinsStartup(t *testing.T) {
	entered := make(chan struct{})
	cfg := helperConfig(t, "hang")
	cfg.BeforeStart = func(ctx context.Context, _ string) error {
		close(entered)
		<-ctx.Done()
		return nil
	}
	factory, err := NewFactory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { _, err := factory.Start(context.Background()); started <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not enter its check")
	}
	if err := factory.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := <-started; !errors.Is(err, context.Canceled) {
		t.Fatalf("startup was not cancelled: %v", err)
	}
	if factory.previous != nil {
		t.Fatal("spawned after terminal shutdown")
	}
}

func TestFactoryCloseTimeoutIsBoundedAndPreventsLateSpawn(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	cfg := helperConfig(t, "hang")
	cfg.BeforeStart = func(context.Context, string) error {
		close(entered)
		<-release // Deliberately uncooperative validation callback.
		return nil
	}
	factory, err := NewFactory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { _, err := factory.Start(context.Background()); started <- err }()
	t.Cleanup(func() {
		close(release)
		if err := <-started; !errors.Is(err, context.Canceled) {
			t.Errorf("late startup did not observe shutdown: %v", err)
		}
		if factory.previous != nil {
			t.Error("late startup spawned after shutdown")
		}
		if err := factory.CloseContext(context.Background()); !errors.Is(err, ErrCleanupFailed) {
			t.Errorf("late completion erased the shutdown timeout: %v", err)
		}
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not enter its check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	before := time.Now()
	err = factory.CloseContext(ctx)
	if !errors.Is(err, ErrCleanupFailed) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing shutdown timeout evidence: %v", err)
	}
	if time.Since(before) > time.Second {
		t.Fatal("shutdown blocked on startup lock beyond its deadline")
	}
	// Another queued Start must also observe terminal shutdown without needing
	// the first callback to return.
	if p, err := factory.Start(context.Background()); p != nil || err == nil {
		t.Fatalf("terminal factory accepted another start: %v, %v", p, err)
	}
}
