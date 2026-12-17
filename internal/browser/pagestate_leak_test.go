package browser

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/cdp"
)

func TestPageStateUntilDialogNoLeak(t *testing.T) {
	ctrl := &BrowserController{}
	ps := &PageState{}

	// Warm up once to initialize the shared dialogCh.
	if err := ctrl.untilDialog(context.Background(), ps, func() error { return nil }); err != nil {
		t.Fatalf("warmup untilDialog: %v", err)
	}

	ps.mu.Lock()
	initialCh := ps.dialogCh
	ps.mu.Unlock()
	if initialCh == nil {
		t.Fatal("expected ps.dialogCh to be lazily initialized")
	}

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	const iterations = 10000
	var wg sync.WaitGroup
	for i := range iterations {
		if i%2 == 0 {
			if err := ctrl.untilDialog(context.Background(), ps, func() error { return nil }); err != nil {
				t.Fatalf("iteration %d normal return: %v", i, err)
			}
		} else {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			wg.Add(1)
			err := ctrl.untilDialog(ctx, ps, func() error {
				defer wg.Done()
				<-ctx.Done()
				return ctx.Err()
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("iteration %d cancelled return = %v, want context.Canceled", i, err)
			}
			wg.Wait()
		}
	}

	ps.mu.Lock()
	afterCh := ps.dialogCh
	ps.mu.Unlock()
	if afterCh != initialCh {
		t.Fatal("expected ps.dialogCh to remain the same single shared channel across 10,000 calls")
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	// Previously 10,000 calls retained >1.2 MB of leaked channels; with a shared
	// broadcast channel retained heap growth should remain minimal (well under 256 KB).
	if after.HeapAlloc > before.HeapAlloc && after.HeapAlloc-before.HeapAlloc > 256*1024 {
		t.Fatalf("unexpected heap growth across %d untilDialog calls: before=%d after=%d delta=%d",
			iterations, before.HeapAlloc, after.HeapAlloc, after.HeapAlloc-before.HeapAlloc)
	}
}

func TestPageStateNavListenersNoTombstones(t *testing.T) {
	ps := &PageState{}

	const iterations = 10000
	for range iterations {
		unsub := ps.addNavListener(func(string) {})
		unsub()
		// Double-unsubscribe must be idempotent and safe.
		unsub()
	}

	ps.mu.Lock()
	gotLen := len(ps.navListeners)
	isNil := ps.navListeners == nil
	ps.mu.Unlock()
	if gotLen != 0 || !isNil {
		t.Fatalf("after %d add/unsub cycles: len(navListeners)=%d, isNil=%v; want 0 and true", iterations, gotLen, isNil)
	}

	// Verify double-unsubscribe of an earlier listener does not remove a newer listener.
	var called atomic.Int32
	unsub1 := ps.addNavListener(func(string) {})
	unsub1()
	unsub2 := ps.addNavListener(func(string) {
		called.Add(1)
	})
	unsub1() // Must not touch listener 2.

	ps.mu.Lock()
	if len(ps.navListeners) != 1 {
		ps.mu.Unlock()
		t.Fatalf("expected 1 active navListener after stale double-unsub, got %d", len(ps.navListeners))
	}
	for _, fn := range ps.navListeners {
		fn("F_0")
	}
	ps.mu.Unlock()
	if called.Load() != 1 {
		t.Fatalf("expected listener 2 to be invoked once, got %d", called.Load())
	}
	unsub2()

	// Verify PageState.close clears navListeners without closing dialogCh.
	_ = ps.addNavListener(func(string) {})
	ps.mu.Lock()
	ps.dialogCh = make(chan struct{})
	ch := ps.dialogCh
	ps.mu.Unlock()

	ps.close()

	ps.mu.Lock()
	closedNavNil := ps.navListeners == nil
	ps.mu.Unlock()
	if !closedNavNil {
		t.Fatal("expected ps.close() to reset ps.navListeners to nil")
	}
	select {
	case <-ch:
		t.Fatal("ps.close() must not close ps.dialogCh")
	default:
	}
}

func TestPageStateUntilDialogConcurrentBroadcastAndReuse(t *testing.T) {
	m := newMockLoadWaitCDP(t, 5000)
	defer m.close()

	runWave := func(wave int) {
		t.Helper()
		const waiters = 8
		var started sync.WaitGroup
		started.Add(waiters)
		errs := make(chan error, waiters)
		releaseFn := make(chan struct{})
		defer close(releaseFn)

		for range waiters {
			go func() {
				err := m.ctrl.untilDialog(context.Background(), m.ps, func() error {
					started.Done()
					<-releaseFn
					return errors.New("fn should not win race over dialog")
				})
				errs <- err
			}()
		}

		// Wait until every goroutine has registered on ps.dialogCh and entered fn().
		started.Wait()

		m.emitEvent(m.ps.SessionID, "Page.javascriptDialogOpening", map[string]any{
			"type":    "alert",
			"message": fmt.Sprintf("wave-%d", wave),
		})

		deadline := time.After(2 * time.Second)
		for i := range waiters {
			select {
			case err := <-errs:
				if err != nil {
					t.Fatalf("wave %d waiter %d returned err=%v, want nil on dialog open", wave, i, err)
				}
			case <-deadline:
				t.Fatalf("wave %d waiter %d timed out waiting for dialog broadcast", wave, i)
			}
		}

		// While dialog is open, untilDialog should return nil immediately.
		if err := m.ctrl.untilDialog(context.Background(), m.ps, func() error {
			t.Errorf("wave %d: fn should not run while dialog is already open", wave)
			return nil
		}); err != nil {
			t.Fatalf("wave %d untilDialog while dialog open: %v", wave, err)
		}

		// Close the dialog and synchronize via a sentinel event on readLoop.
		syncDone := make(chan struct{}, 1)
		m.ctrl.mu.Lock()
		cl := m.ctrl.client
		m.ctrl.mu.Unlock()
		unsubSync := cl.Subscribe(m.ps.SessionID, "Test.dialogSync", func(cdp.Event) {
			syncDone <- struct{}{}
		})
		defer unsubSync()

		m.emitEvent(m.ps.SessionID, "Page.javascriptDialogClosed", map[string]any{"result": true})
		m.emitEvent(m.ps.SessionID, "Test.dialogSync", nil)
		select {
		case <-syncDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("wave %d timed out waiting for Page.javascriptDialogClosed", wave)
		}

		if m.ps.hasDialog() {
			t.Fatalf("wave %d expected ps.dialog to be nil after Page.javascriptDialogClosed", wave)
		}
	}

	runWave(1)
	runWave(2)
}

func BenchmarkPageFrameNavigatedReadLoop(b *testing.B) {
	for _, completedBatches := range []int{0, 100, 1000, 10000, 50000} {
		b.Run(fmt.Sprintf("batches_%d", completedBatches), func(b *testing.B) {
			m := newMockLoadWaitCDP(b, 5000)
			defer m.close()

			for range completedBatches {
				unsub := m.ps.addNavListener(func(string) {})
				unsub()
			}

			done := make(chan struct{}, 1)
			m.ctrl.mu.Lock()
			cl := m.ctrl.client
			m.ctrl.mu.Unlock()
			unsubSync := cl.Subscribe(m.ps.SessionID, "Test.sync", func(cdp.Event) {
				done <- struct{}{}
			})
			defer unsubSync()

			params := map[string]any{
				"frame": map[string]any{
					"id":  "F_0",
					"url": "https://example.test/page",
				},
			}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				m.emitEvent(m.ps.SessionID, "Page.frameNavigated", params)
				m.emitEvent(m.ps.SessionID, "Test.sync", nil)
				<-done
			}
			b.StopTimer()
		})
	}
}
