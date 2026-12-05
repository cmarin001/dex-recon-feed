package scheduler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

type Priority uint8

const (
	Held Priority = iota
	Watched
	Discovery
	Backfill
)

type item[K comparable, V any] struct {
	key   K
	done  chan struct{}
	value V
	err   error
}
type flightKey[K comparable] struct {
	key  K
	held bool
}
type queue[K comparable, V any] struct {
	mu      sync.Mutex
	lanes   [4]chan *item[K, V]
	pending map[flightKey[K]]*item[K, V]
}

type Batcher[K comparable, V any] struct {
	queue[K, V]
	lifetime context.Context
	dispatch func(context.Context, Priority, []K) (map[K]V, error)
	window   time.Duration
	max      int
	batches  [31]atomic.Uint64
}

func NewBatcher[K comparable, V any](ctx context.Context, max int, window time.Duration, dispatch func(context.Context, Priority, []K) (map[K]V, error)) *Batcher[K, V] {
	b := &Batcher[K, V]{lifetime: ctx, dispatch: dispatch, window: window, max: max}
	b.pending = make(map[flightKey[K]]*item[K, V])
	for i := range b.lanes {
		b.lanes[i] = make(chan *item[K, V], 512)
	}
	go b.run(true)
	go b.run(false)
	return b
}

func (b *Batcher[K, V]) Get(ctx context.Context, key K, priority Priority) (V, error) {
	var empty V
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if priority > Backfill {
		return empty, errors.New("invalid_priority")
	}
	b.mu.Lock()
	if b.lifetime.Err() != nil {
		b.mu.Unlock()
		return empty, b.lifetime.Err()
	}
	flight := flightKey[K]{key, priority == Held}
	work := b.pending[flight]
	if work == nil {
		work = &item[K, V]{key: key, done: make(chan struct{})}
		select {
		case b.lanes[priority] <- work:
			b.pending[flight] = work
		default:
			b.mu.Unlock()
			return empty, errors.New("outbound_queue_full")
		}
	}
	b.mu.Unlock()
	select {
	case <-ctx.Done():
		return empty, ctx.Err()
	case <-b.lifetime.Done():
		return empty, b.lifetime.Err()
	case <-work.done:
		return work.value, work.err
	}
}
func (b *Batcher[K, V]) Depth() [4]int {
	return [4]int{len(b.lanes[0]), len(b.lanes[1]), len(b.lanes[2]), len(b.lanes[3])}
}
func (b *Batcher[K, V]) Histogram() [31]uint64 {
	var out [31]uint64
	for i := range out {
		out[i] = b.batches[i].Load()
	}
	return out
}

func (b *Batcher[K, V]) next(held bool) (*item[K, V], Priority) {
	if held {
		select {
		case w := <-b.lanes[Held]:
			return w, Held
		case <-b.lifetime.Done():
			return nil, Held
		}
	}
	for p := Watched; p <= Backfill; p++ {
		select {
		case w := <-b.lanes[p]:
			return w, p
		default:
		}
	}
	select {
	case w := <-b.lanes[Watched]:
		return w, Watched
	case w := <-b.lanes[Discovery]:
		return w, Discovery
	case w := <-b.lanes[Backfill]:
		return w, Backfill
	case <-b.lifetime.Done():
		return nil, Backfill
	}
}

func (b *Batcher[K, V]) run(held bool) {
	for b.lifetime.Err() == nil {
		first, p := b.next(held)
		if first == nil {
			return
		}
		batch := []*item[K, V]{first}
		delay := b.window
		if held {
			delay = 10 * time.Millisecond
		}
		timer := time.NewTimer(delay)
	collect:
		for len(batch) < b.max {
			select {
			case w := <-b.lanes[p]:
				batch = append(batch, w)
			case <-timer.C:
				break collect
			case <-b.lifetime.Done():
				timer.Stop()
				return
			}
		}
		timer.Stop()
		keys := make([]K, len(batch))
		for i, w := range batch {
			keys[i] = w.key
		}
		b.batches[len(batch)].Add(1)
		rows, err := b.dispatch(b.lifetime, p, keys)
		b.mu.Lock()
		for _, w := range batch {
			w.value, w.err = rows[w.key], err
			delete(b.pending, flightKey[K]{w.key, p == Held})
			close(w.done)
		}
		b.mu.Unlock()
	}
}
