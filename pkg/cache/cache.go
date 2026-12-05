// Package cache separates HTTP response reuse from observation freshness.
package cache

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Policy struct {
	Until          time.Time
	ETag, Modified string
	Store          bool
}

func ResponsePolicy(header http.Header, now time.Time) Policy {
	p := Policy{Until: now, ETag: header.Get("ETag"), Modified: header.Get("Last-Modified"), Store: true}
	seconds := int64(-1)
	noCache := false
	for _, value := range header.Values("Cache-Control") {
		for _, directive := range strings.Split(value, ",") {
			key, raw, _ := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(key) {
			case "no-store":
				p.Store = false
			case "no-cache":
				noCache = true
			case "max-age":
				n, err := strconv.ParseInt(strings.Trim(raw, "\""), 10, 32)
				if err == nil && n >= 0 && (seconds < 0 || n < seconds) {
					seconds = n
				}
			}
		}
	}
	if header.Get("Date") != "" && seconds < 0 {
		sent, err := http.ParseTime(header.Get("Date"))
		expires, expiryErr := http.ParseTime(header.Get("Expires"))
		if err == nil && expiryErr == nil {
			seconds = int64(expires.Sub(sent) / time.Second)
		}
	}
	age, _ := strconv.ParseInt(header.Get("Age"), 10, 32)
	if sent, err := http.ParseTime(header.Get("Date")); err == nil {
		age = max(age, int64(now.Sub(sent)/time.Second))
	}
	if p.Store && !noCache && seconds > max(age, 0) {
		// A metadata deadline does not extend the caller's evidence deadline.
		p.Until = now.Add(time.Duration(seconds-max(age, 0)) * time.Second)
	}
	return p
}

type Entry[V any] struct {
	Value    V
	Policy   Policy
	Observed time.Time
	Absent   bool
	Bytes    int
}

type Store[K comparable, V any] struct {
	mu                       sync.Mutex
	rows                     map[K]Entry[V]
	maxRows, maxBytes, bytes int
	hits, misses             atomic.Uint64
}

func New[K comparable, V any](rows, bytes int) *Store[K, V] {
	return &Store[K, V]{rows: make(map[K]Entry[V]), maxRows: rows, maxBytes: bytes}
}
func (s *Store[K, V]) Get(key K, now time.Time) (Entry[V], bool) {
	s.mu.Lock()
	row, ok := s.rows[key]
	s.mu.Unlock()
	fresh := ok && now.Before(row.Policy.Until)
	if fresh {
		s.hits.Add(1)
	} else {
		s.misses.Add(1)
	}
	return row, fresh
}
func (s *Store[K, V]) Put(key K, row Entry[V]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.rows[key]; ok {
		s.bytes -= old.Bytes
		delete(s.rows, key)
	}
	if !row.Policy.Store || row.Bytes < 1 || row.Bytes > s.maxBytes {
		return
	}
	for len(s.rows) >= s.maxRows || s.bytes+row.Bytes > s.maxBytes {
		for k, old := range s.rows {
			delete(s.rows, k)
			s.bytes -= old.Bytes
			break
		}
	}
	s.rows[key] = row
	s.bytes += row.Bytes
}
func (s *Store[K, V]) Stats() (hits, misses uint64) { return s.hits.Load(), s.misses.Load() }
