package concurrency

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Ported from apps/api/test/concurrency-limit.test.ts, with the waiting order and cancellation
// that Go adds.

func TestNeverRunsMoreThanMaxTasksAtOnceAndRunsEveryTask(t *testing.T) {
	limit, err := NewLimit(2)
	if err != nil {
		t.Fatal(err)
	}
	var running, peak atomic.Int32
	results := make([]int, 10)
	var wg sync.WaitGroup

	for i := range results {
		wg.Go(func() {
			err := limit.Do(t.Context(), func() error {
				now := running.Add(1)
				for {
					old := peak.Load()
					if now <= old || peak.CompareAndSwap(old, now) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				running.Add(-1)
				results[i] = i
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	if got := peak.Load(); got != 2 {
		t.Errorf("peak = %d, want 2", got)
	}
	if want := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}; !slices.Equal(results, want) {
		t.Errorf("results = %v", results)
	}
}

func TestFreesTheSlotOfATaskThatFails(t *testing.T) {
	limit, err := NewLimit(1)
	if err != nil {
		t.Fatal(err)
	}
	errTask := errors.New("task failed")

	if err := limit.Do(t.Context(), func() error { return errTask }); !errors.Is(err, errTask) {
		t.Fatalf("Do = %v, want the task's error", err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = limit.Do(t.Context(), func() error { panic("task panicked") })
	}()

	ran := false
	if err := limit.Do(t.Context(), func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("next task: ran %v, err %v", ran, err)
	}
}

func TestRejectsALimitThatIsNotPositive(t *testing.T) {
	for _, maxTasks := range []int{0, -1} {
		if _, err := NewLimit(maxTasks); !errors.Is(err, ErrInvalidMax) {
			t.Errorf("NewLimit(%d) = %v", maxTasks, err)
		}
	}
}

func TestWaitingTasksRunInArrivalOrder(t *testing.T) {
	limit, err := NewLimit(1)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	holding := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = limit.Do(t.Context(), func() error {
			close(holding)
			<-release
			return nil
		})
	})
	<-holding

	var mu sync.Mutex
	var order []int
	for i := range 5 {
		wg.Go(func() {
			_ = limit.Do(t.Context(), func() error {
				mu.Lock()
				order = append(order, i)
				mu.Unlock()
				return nil
			})
		})
		// Time for this waiter to block on the full channel before the next one starts. The runtime
		// does not say when it has; one that blocked late would fail the test, never pass it.
		time.Sleep(20 * time.Millisecond)
	}
	close(release)
	wg.Wait()

	if want := []int{0, 1, 2, 3, 4}; !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestAWaitingTaskGivesUpWhenItsContextEnds(t *testing.T) {
	limit, err := NewLimit(1)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	holding := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = limit.Do(t.Context(), func() error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ran := false
	err = limit.Do(ctx, func() error { ran = true; return nil })

	close(release)
	<-done
	if !errors.Is(err, context.Canceled) || ran {
		t.Errorf("Do = %v, ran %v; want context.Canceled without running", err, ran)
	}
}
