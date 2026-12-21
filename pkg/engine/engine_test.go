package engine_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/r-umemoto/trading-bot/pkg/engine"
)

type mockUseCaseHandler struct {
	startFunc       func(ctx context.Context) error
	forceExitFunc   func(ctx context.Context) error
	shutdownFunc    func(ctx context.Context) error
	printReportFunc func(enableCSV bool)
}

func (m *mockUseCaseHandler) Start(ctx context.Context) error {
	if m.startFunc != nil {
		return m.startFunc(ctx)
	}
	return nil
}

func (m *mockUseCaseHandler) ForceExit(ctx context.Context) error {
	if m.forceExitFunc != nil {
		return m.forceExitFunc(ctx)
	}
	return nil
}

func (m *mockUseCaseHandler) Shutdown(ctx context.Context) error {
	if m.shutdownFunc != nil {
		return m.shutdownFunc(ctx)
	}
	return nil
}

func (m *mockUseCaseHandler) PrintReport(enableCSV bool) {
	if m.printReportFunc != nil {
		m.printReportFunc(enableCSV)
	}
}

func TestNewEngine(t *testing.T) {
	mockUC := &mockUseCaseHandler{}
	eng := engine.NewEngine(mockUC)
	if eng == nil {
		t.Fatal("expected NewEngine to return a non-nil Engine")
	}
}

func TestPrintReport(t *testing.T) {
	called := false
	var passedEnableCSV bool
	mockUC := &mockUseCaseHandler{
		printReportFunc: func(enableCSV bool) {
			called = true
			passedEnableCSV = enableCSV
		},
	}
	eng := engine.NewEngine(mockUC)
	eng.PrintReport(true)

	if !called {
		t.Error("expected PrintReport to be called on usecase")
	}
	if !passedEnableCSV {
		t.Error("expected enableCSV=true to be passed to usecase.PrintReport")
	}
}

func TestEngineRun_Success(t *testing.T) {
	var mu sync.Mutex
	startCalled := false
	shutdownCalled := false

	mockUC := &mockUseCaseHandler{
		startFunc: func(ctx context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			startCalled = true
			return nil
		},
		shutdownFunc: func(ctx context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			shutdownCalled = true
			return nil
		},
	}

	eng := engine.NewEngine(mockUC)
	ctx, cancel := context.WithCancel(context.Background())

	// Run inside a goroutine since it will block until ctx is done or kill switch triggers
	errChan := make(chan error, 1)
	go func() {
		errChan <- eng.Run(ctx)
	}()

	// Wait a moment to ensure Start is called
	time.Sleep(50 * time.Millisecond)

	// Cancel the context to trigger the shutdown
	cancel()

	// Wait for Run to return
	var err error
	select {
	case err = <-errChan:
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for Run to return")
	}

	if err != nil {
		t.Errorf("expected Run to return nil, got: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !startCalled {
		t.Error("expected usecase.Start to be called")
	}
	if !shutdownCalled {
		t.Error("expected usecase.Shutdown to be called")
	}
}

func TestEngineRun_StartError(t *testing.T) {
	startErr := errors.New("start failed")
	cleanupCalled := false
	mockUC := &mockUseCaseHandler{
		startFunc: func(ctx context.Context) error {
			return startErr
		},
		shutdownFunc: func(ctx context.Context) error {
			t.Error("usecase.Shutdown should not be called when Start fails")
			return nil
		},
	}

	eng := engine.NewEngine(mockUC, func() {
		cleanupCalled = true
	})
	ctx := context.Background()

	err := eng.Run(ctx)
	if !errors.Is(err, startErr) {
		t.Errorf("expected error %v, got %v", startErr, err)
	}
	if !cleanupCalled {
		t.Error("expected cleanup functions to run even when Start fails")
	}
}

func TestEngineRun_ShutdownError(t *testing.T) {
	shutdownErr := errors.New("shutdown failed")
	mockUC := &mockUseCaseHandler{
		startFunc: func(ctx context.Context) error {
			return nil
		},
		shutdownFunc: func(ctx context.Context) error {
			return shutdownErr
		},
	}

	eng := engine.NewEngine(mockUC)
	ctx, cancel := context.WithCancel(context.Background())

	errChan := make(chan error, 1)
	go func() {
		errChan <- eng.Run(ctx)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	var err error
	select {
	case err = <-errChan:
	case <-time.After(1 * time.Second):
		t.Fatal("timeout waiting for Run to return")
	}

	if !errors.Is(err, shutdownErr) {
		t.Errorf("expected error %v, got %v", shutdownErr, err)
	}
}

func TestResolveKillSwitchTime(t *testing.T) {
	t.Setenv("BOT_EXIT_TIME", "")
	if h, m := engine.ResolveKillSwitchTime(); h != 15 || m != 32 {
		t.Fatalf("expected default 15:32, got %02d:%02d", h, m)
	}

	t.Setenv("BOT_EXIT_TIME", "15:25")
	if h, m := engine.ResolveKillSwitchTime(); h != 15 || m != 25 {
		t.Fatalf("expected override 15:25, got %02d:%02d", h, m)
	}

	t.Setenv("BOT_EXIT_TIME", "invalid")
	if h, m := engine.ResolveKillSwitchTime(); h != 15 || m != 32 {
		t.Fatalf("expected fallback 15:32 on invalid input, got %02d:%02d", h, m)
	}
}

func TestResolveForceExitTime(t *testing.T) {
	t.Setenv("BOT_FORCE_EXIT_TIME", "")
	if h, m := engine.ResolveForceExitTime(); h != 15 || m != 23 {
		t.Fatalf("expected default 15:23, got %02d:%02d", h, m)
	}

	t.Setenv("BOT_FORCE_EXIT_TIME", "15:20")
	if h, m := engine.ResolveForceExitTime(); h != 15 || m != 20 {
		t.Fatalf("expected override 15:20, got %02d:%02d", h, m)
	}

	t.Setenv("BOT_FORCE_EXIT_TIME", "invalid")
	if h, m := engine.ResolveForceExitTime(); h != 15 || m != 23 {
		t.Fatalf("expected fallback 15:23 on invalid input, got %02d:%02d", h, m)
	}
}
