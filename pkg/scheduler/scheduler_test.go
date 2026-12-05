package scheduler

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchBoundariesAndDuplicates(t *testing.T) {
	for _, n := range []int{1, 30, 31, 500} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var calls atomic.Int64
			b := NewBatcher(ctx, 30, 250*time.Millisecond, func(_ context.Context, _ Priority, keys []int) (map[int]int, error) {
				calls.Add(1)
				rows := make(map[int]int)
				for _, k := range keys {
					rows[k] = k
				}
				return rows, nil
			})
			var wg sync.WaitGroup
			// The same provider HTTP cache will absorb duplicates after a batch
			// completes. Here only concurrently pending keys are under test.
			for k := 1; k <= n; k++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if got, err := b.Get(ctx, k, Watched); err != nil || got != k {
						t.Errorf("%d, %v", got, err)
					}
				}()
			}
			wg.Wait()
			if got, want := calls.Load(), int64((n+29)/30); got != want {
				t.Fatalf("calls=%d, want %d", got, want)
			}
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	b := NewBatcher(ctx, 30, 250*time.Millisecond, func(_ context.Context, _ Priority, keys []int) (map[int]int, error) {
		close(started)
		<-release
		return map[int]int{keys[0]: 42}, nil
	})
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := b.Get(ctx, 1, Watched)
			if got != 42 || err != nil {
				t.Errorf("%d %v", got, err)
			}
		}()
	}
	<-started
	close(release)
	wg.Wait()
	if b.Histogram()[1] != 1 {
		t.Fatal("duplicate outbound batch")
	}
}

func TestHeldMarksUnderBackfillStarvation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := make(chan struct{})
	b := NewBatcher(ctx, 30, 250*time.Millisecond, func(ctx context.Context, p Priority, ids []string) (map[string]string, error) {
		if p == Backfill {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return map[string]string{ids[0]: "usable"}, nil
	})
	go func() { _, _ = b.Get(ctx, "backfill", Backfill) }()
	<-started
	deadline, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	if got, err := b.Get(deadline, "held", Held); err != nil || got != "usable" {
		t.Fatalf("held lane delayed: %s %v", got, err)
	}
}

func TestLedgerRetainsDebtAndFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger")
	if _, err := Open(path); !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	if err := Initialize(path); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Open(path); !errors.Is(err, ErrUncertain) {
		t.Fatal("second coordinator acquired lease", err)
	}
	b := []Bucket{{"shared", Limit{time.Minute, 2, 1}}}
	if err = l.Acquire("endpoint", b, 1, false); err != nil {
		t.Fatal(err)
	}
	if err = l.Acquire("endpoint", b, 1, false); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	if err = l.Acquire("endpoint", b, 1, true); err != nil {
		t.Fatal(err)
	}
	if err = l.Result("endpoint", 429, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err = l.Acquire("endpoint", b, 1, true); !errors.Is(err, ErrCooldown) {
		t.Fatal(err)
	}
	if err = l.Acquire("other", b, 1, true); !errors.Is(err, ErrBudget) {
		t.Fatal(err)
	}
	l.now = func() time.Time { return time.Unix(10, 0) }
	if err = l.Acquire("other", b, 1, true); !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
}
