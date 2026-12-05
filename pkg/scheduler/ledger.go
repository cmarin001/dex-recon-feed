// Package scheduler owns dispatch quotas shared by one outbound coordinator.
package scheduler

import (
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var (
	ErrUncertain = errors.New("outbound_state_uncertain")
	ErrCooldown  = errors.New("outbound_cooldown")
	ErrBudget    = errors.New("outbound_quota_exhausted")
	ErrDenied    = errors.New("outbound_access_denied")
)

type Limit struct {
	Window time.Duration
	Max    int64
	// Reserved is capacity lower priorities may not consume.
	Reserved int64
}

type Bucket struct {
	Key   string
	Limit Limit
}
type debit struct {
	At   int64
	Cost int64
}
type gate struct {
	Until    int64
	Failures int
	Denied   bool
	Probe    bool
}
type state struct {
	Version int
	Last    int64
	Debits  map[string][]debit
	Gates   map[string]gate
}

type Ledger struct {
	mu     sync.Mutex
	lock   *os.File
	path   string
	state  state
	failed bool
	now    func() time.Time
}

// Open holds an exclusive lease for the ledger's lifetime. All workers for
// an egress IP must share this volume and use the same coordinator process.
func Open(path string) (*Ledger, error) {
	l := &Ledger{path: path, now: time.Now}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, ErrUncertain
	}
	l.lock = lock
	file, err := os.Open(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Explicit initialization is required. A missing existing ledger
		// must never refill every provider budget after a bad mount.
		l.Close()
		return nil, ErrUncertain
	case err != nil:
		l.Close()
		return nil, err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 64<<20))
	if decoder.Decode(&l.state) != nil || decoder.Decode(new(any)) != io.EOF ||
		l.state.Version != 1 || l.state.Last <= 0 || l.state.Debits == nil || l.state.Gates == nil {
		l.Close()
		return nil, ErrUncertain
	}
	for _, rows := range l.state.Debits {
		for _, row := range rows {
			if row.At <= 0 || row.At > l.state.Last || row.Cost <= 0 {
				l.Close()
				return nil, ErrUncertain
			}
		}
	}
	return l, nil
}

// Initialize is an explicit provisioning operation on a new volume.
func Initialize(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(state{Version: 1, Last: time.Now().UnixNano(), Debits: map[string][]debit{}, Gates: map[string]gate{}})
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return syncDir(path)
}

func syncDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failed = true
	return l.lock.Close()
}

func (l *Ledger) save() error {
	file, err := os.CreateTemp(filepath.Dir(l.path), ".quota-*")
	if err == nil {
		defer os.Remove(file.Name())
		err = json.NewEncoder(file).Encode(l.state)
		if err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(file.Name(), l.path)
		}
		if err == nil {
			err = syncDir(l.path)
		}
	}
	if err != nil {
		l.failed = true
		return ErrUncertain
	}
	return nil
}

func (l *Ledger) clock() (time.Time, error) {
	now := l.now()
	if l.failed || now.UnixNano() < l.state.Last {
		return time.Time{}, ErrUncertain
	}
	return now, nil
}

// Acquire atomically debits the endpoint and every shared parent budget
// before dispatch. Long windows are conservatively aggregated by UTC hour.
func (l *Ledger) Acquire(scope string, buckets []Bucket, cost int64, held bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, err := l.clock()
	if err != nil {
		return err
	}
	g := l.state.Gates[scope]
	if g.Denied {
		return ErrDenied
	}
	if g.Until > now.UnixNano() {
		return ErrCooldown
	}
	if len(buckets) == 0 || cost <= 0 {
		return ErrBudget
	}
	kept := make([][]debit, len(buckets))
	for i, b := range buckets {
		max := b.Limit.Max
		if !held {
			max -= b.Limit.Reserved
		}
		cutoff := now.Add(-b.Limit.Window)
		if b.Limit.Window >= 24*time.Hour {
			cutoff = cutoff.Truncate(time.Hour)
		}
		used := int64(0)
		rows := l.state.Debits[b.Key]
		start := 0
		for start < len(rows) && rows[start].At < cutoff.UnixNano() {
			start++
		}
		kept[i] = rows[start:]
		for _, row := range kept[i] {
			if row.Cost > max-used {
				return ErrBudget
			}
			used += row.Cost
		}
		if cost > max-used {
			return ErrBudget
		}
	}
	for i, b := range buckets {
		at := now.UnixNano()
		if b.Limit.Window >= 24*time.Hour {
			at = now.Truncate(time.Hour).UnixNano()
		}
		rows := kept[i]
		if len(rows) > 0 && rows[len(rows)-1].At == at {
			rows[len(rows)-1].Cost += cost
		} else {
			rows = append(rows, debit{at, cost})
		}
		l.state.Debits[b.Key] = rows
	}
	if g.Failures > 0 {
		// One half-open request is admitted until an outcome is recorded.
		g.Until = now.Add(15 * time.Second).UnixNano()
		g.Probe = true
		l.state.Gates[scope] = g
	}
	l.state.Last = now.UnixNano()
	return l.save()
}

func (l *Ledger) Result(scope string, status int, retry time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now, err := l.clock()
	if err != nil {
		return err
	}
	g := l.state.Gates[scope]
	switch {
	case status == 403 || status == 401:
		g.Denied = true
	case status == 429 || status == 402 || status >= 500 || status == 0:
		g.Failures = min(g.Failures+1, 8)
		g.Probe = false
		if status == 402 && retry < time.Hour {
			retry = time.Hour
		}
		if retry <= 0 {
			retry = time.Duration(rand.Int64N(int64(time.Second) << g.Failures))
		}
		g.Until = max(g.Until, now.Add(retry).UnixNano())
	default:
		if !g.Probe {
			return nil
		}
		g = gate{Denied: g.Denied}
	}
	l.state.Gates[scope] = g
	l.state.Last = now.UnixNano()
	return l.save()
}

// Status exposes totals for bounded, configured buckets only.
func (l *Ledger) Status() map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	used := make(map[string]int64)
	for key, rows := range l.state.Debits {
		for _, row := range rows {
			used[key] += row.Cost
		}
	}
	_, err := l.clock()
	return map[string]any{"used": used, "dispatch_uncertain": err != nil}
}
