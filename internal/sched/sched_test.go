package sched

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestSchedulerRunsPeriodicallyAndStops is the FR-7 core: jobs tick, stop
// cleanly, and never block the caller of Start.
func TestSchedulerRunsPeriodicallyAndStops(t *testing.T) {
	var runs atomic.Int64
	s := New(testLogger(), 10)
	if err := s.Add(Job{
		Name:     "tick",
		Interval: 10 * time.Millisecond,
		Run: func(ctx context.Context) error {
			runs.Add(1)
			return nil
		},
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	start := time.Now()
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Start blocked for %v; it must return immediately (FR-7.7)", elapsed)
	}

	deadline := time.After(2 * time.Second)
	for runs.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("only %d runs, want >= 3", runs.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}

	s.Stop()
	after := runs.Load()
	time.Sleep(50 * time.Millisecond)
	if runs.Load() != after {
		t.Fatalf("job kept running after Stop: %d -> %d", after, runs.Load())
	}
	if len(s.History()) == 0 {
		t.Fatal("History() is empty, want recorded runs (FR-7.4)")
	}
}

// TestJobsDoNotOverlap covers FR-7.3 mutual exclusion.
func TestJobsDoNotOverlap(t *testing.T) {
	var concurrent, maxConcurrent atomic.Int64
	s := New(testLogger(), 10)
	_ = s.Add(Job{
		Name:     "slow",
		Interval: 5 * time.Millisecond,
		Run: func(ctx context.Context) error {
			cur := concurrent.Add(1)
			for {
				old := maxConcurrent.Load()
				if cur <= old || maxConcurrent.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			concurrent.Add(-1)
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-ctx.Done()
	s.Stop()

	if maxConcurrent.Load() > 1 {
		t.Fatalf("max concurrent executions = %d, want 1", maxConcurrent.Load())
	}
}

// TestTriggerRunsJobOnDemand covers FR-7.3 manual triggering.
func TestTriggerRunsJobOnDemand(t *testing.T) {
	var runs atomic.Int64
	s := New(testLogger(), 10)
	_ = s.Add(Job{
		Name:     "manual",
		Interval: time.Hour,
		Run: func(ctx context.Context) error {
			runs.Add(1)
			return nil
		},
	})

	run, err := s.Trigger("manual")
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	if run.Err != "" {
		t.Fatalf("run error: %s", run.Err)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
	if _, err := s.Trigger("nope"); err == nil {
		t.Fatal("Trigger on unknown job should fail")
	}
}
