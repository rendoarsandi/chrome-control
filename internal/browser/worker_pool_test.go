package browser

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunBoundedFrameWorkersZeroOrNegativeCount(t *testing.T) {
	for _, count := range []int{0, -1, -10} {
		var calls atomic.Int32
		runBoundedFrameWorkers(context.Background(), count, maxSnapshotFrameWorkers, func(int) {
			calls.Add(1)
		})
		if got := calls.Load(); got != 0 {
			t.Fatalf("count=%d: expected 0 calls, got %d", count, got)
		}
	}
}

func TestRunBoundedFrameWorkersNonPositiveMaxWorkers(t *testing.T) {
	for _, maxWorkers := range []int{0, -1, -5} {
		const count = 6
		seen := make([]atomic.Int32, count)
		var inFlight atomic.Int32
		var maxInFlight atomic.Int32

		runBoundedFrameWorkers(context.Background(), count, maxWorkers, func(idx int) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			seen[idx].Add(1)
			inFlight.Add(-1)
		})

		if got := maxInFlight.Load(); got != 1 {
			t.Fatalf("maxWorkers=%d: expected clamped concurrency of 1, got %d", maxWorkers, got)
		}
		for i := 0; i < count; i++ {
			if got := seen[i].Load(); got != 1 {
				t.Fatalf("maxWorkers=%d: index %d visited %d times, want 1", maxWorkers, i, got)
			}
		}
	}
}

func TestRunBoundedFrameWorkersConcurrencyCap(t *testing.T) {
	const count = 16
	const capWorkers = 4

	seen := make([]atomic.Int32, count)
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	runBoundedFrameWorkers(context.Background(), count, capWorkers, func(idx int) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		seen[idx].Add(1)
		inFlight.Add(-1)
	})

	if got := maxInFlight.Load(); got != capWorkers {
		t.Fatalf("expected peak concurrency %d, got %d", capWorkers, got)
	}
	for i := 0; i < count; i++ {
		if got := seen[i].Load(); got != 1 {
			t.Fatalf("index %d visited %d times, want 1", i, got)
		}
	}
}

func TestRunBoundedFrameWorkersContextCancellation(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var calls atomic.Int32
		runBoundedFrameWorkers(ctx, 10, 4, func(int) {
			calls.Add(1)
		})
		if got := calls.Load(); got != 0 {
			t.Fatalf("expected 0 calls for pre-canceled context, got %d", got)
		}
	})

	t.Run("canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const count = 20
		var calls atomic.Int32
		runBoundedFrameWorkers(ctx, count, 1, func(idx int) {
			calls.Add(1)
			if idx == 0 {
				cancel()
			}
		})
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected single worker to stop after cancellation (1 call), got %d", got)
		}
	})
}

func TestRunBoundedFrameWorkersBackgroundContextCompletes(t *testing.T) {
	callerCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if callerCtx.Err() == nil {
		t.Fatal("expected callerCtx to be canceled")
	}

	const count = 12
	seen := make([]atomic.Int32, count)
	runBoundedFrameWorkers(context.Background(), count, maxSnapshotFrameWorkers, func(idx int) {
		seen[idx].Add(1)
	})
	for i := 0; i < count; i++ {
		if got := seen[i].Load(); got != 1 {
			t.Fatalf("index %d visited %d times, want 1", i, got)
		}
	}

	// Nil context should also complete all work safely.
	var nilCtxCalls atomic.Int32
	runBoundedFrameWorkers(nil, 4, 2, func(int) {
		nilCtxCalls.Add(1)
	})
	if got := nilCtxCalls.Load(); got != 4 {
		t.Fatalf("nil context: expected 4 calls, got %d", got)
	}
}
