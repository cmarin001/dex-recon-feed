package main

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type cacheKey struct{ provider, pool string }

type flight struct {
	done    chan struct{}
	reading poolReading
	err     error
}

type collector struct {
	lifetime   context.Context
	sources    []provider
	maxAge     time.Duration
	capacity   int
	slots      chan struct{}
	capture    *capture
	replay     map[string]observation
	candidates *candidateReplay
	production *production

	mu       sync.Mutex
	cache    map[cacheKey]poolReading
	inFlight map[cacheKey]*flight
}

func newCollector(ctx context.Context, sources []provider, maxAge time.Duration, capacity int) *collector {
	return &collector{lifetime: ctx, sources: sources, maxAge: maxAge, capacity: capacity,
		slots: make(chan struct{}, 4), cache: make(map[cacheKey]poolReading), inFlight: make(map[cacheKey]*flight)}
}

func (c *collector) remember(key cacheKey, reading poolReading) {
	now := time.Now()
	base, baseErr := reading.forTarget(reading.Base, "base", now, c.maxAge)
	quote, quoteErr := reading.forTarget(reading.Quote, "quote", now, c.maxAge)
	if baseErr != nil && quoteErr != nil {
		return
	}
	c.mu.Lock()
	prior, exists := c.cache[key]
	if exists && !prior.Collected.Before(reading.Collected) {
		c.mu.Unlock()
		return
	}
	if !exists && len(c.cache) >= c.capacity {
		oldest, at := key, reading.Collected
		for candidate, row := range c.cache {
			if !row.Collected.After(at) {
				oldest, at = candidate, row.Collected
			}
		}
		if oldest == key {
			c.mu.Unlock()
			return
		}
		delete(c.cache, oldest)
	}
	c.cache[key] = reading
	c.mu.Unlock()
	if c.capture != nil {
		if baseErr == nil {
			c.capture.write(base)
		}
		if quoteErr == nil {
			c.capture.write(quote)
		}
	}
}

func (c *collector) read(ctx context.Context, source provider, pool string) (poolReading, error) {
	key := cacheKey{source.name(), pool}
	c.mu.Lock()
	if cached, ok := c.cache[key]; ok && time.Since(cached.Collected) <= c.maxAge &&
		(cached.ProviderObserved == nil || time.Since(*cached.ProviderObserved) <= c.maxAge) {
		c.mu.Unlock()
		return cached, nil
	}
	task := c.inFlight[key]
	if task == nil {
		select {
		case c.slots <- struct{}{}:
			task = &flight{done: make(chan struct{})}
			c.inFlight[key] = task
			go c.fetch(source, key, task)
		default:
			c.mu.Unlock()
			return poolReading{}, failed("busy")
		}
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return poolReading{}, failed("deadline")
	case <-task.done:
		return task.reading, task.err
	}
}

func (c *collector) fetch(source provider, key cacheKey, task *flight) {
	ctx, cancel := context.WithTimeout(c.lifetime, 2*time.Second)
	defer cancel()
	task.reading, task.err = source.pool(ctx, key.pool)
	if task.err == nil {
		if task.reading.Pool != key.pool || task.reading.Chain != "solana" || task.reading.Provider != source.name() {
			task.err = failed("identity_mismatch")
		} else {
			c.remember(key, task.reading)
		}
	}
	c.mu.Lock()
	delete(c.inFlight, key)
	<-c.slots
	close(task.done)
	c.mu.Unlock()
}

func (c *collector) resolve(ctx context.Context, pool, mint, side string) (observation, error) {
	if c.replay != nil {
		if side == "" {
			side = "base"
			if quote, ok := c.replay[pool+":quote"]; mint != "" && ok && quote.Tracked == mint {
				side = "quote"
			}
		}
		row, ok := c.replay[pool+":"+side]
		if !ok {
			return observation{}, failed("not_found")
		}
		if mint != "" && row.Tracked != mint {
			return observation{}, failed("identity_mismatch")
		}
		return row, row.validate(time.Now(), c.maxAge)
	}
	exhausted := failed("no_usable_source")
	for _, source := range c.sources {
		if ctx.Err() != nil {
			return observation{}, failed("deadline")
		}
		reading, err := c.read(ctx, source, pool)
		if ctx.Err() != nil {
			return observation{}, failed("deadline")
		}
		if err == nil {
			var result observation
			orientation := side
			if orientation == "" && mint != "" && reading.Quote == mint {
				orientation = "quote"
			}
			result, err = reading.forTarget(mint, orientation, time.Now(), c.maxAge)
			if err == nil {
				return result, nil
			}
		}
		exhausted.Causes = append(exhausted.Causes, attempt{Provider: source.name(), Code: reason(err)})
	}
	return observation{}, exhausted
}

func (c *collector) poll(ctx context.Context, primary discoveryProvider, watch []string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if primary != nil {
			call, cancel := context.WithTimeout(ctx, 2*time.Second)
			rows, err := primary.newPools(call)
			cancel()
			if err != nil {
				slog.Warn("new_pool_poll_failed", "code", reason(err))
			}
			for _, row := range rows {
				c.remember(cacheKey{row.Provider, row.Pool}, row)
			}
		}
		for _, pool := range watch {
			call, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, err := c.resolve(call, pool, "", "")
			cancel()
			if err != nil {
				slog.Warn("watched_pool_refresh_failed", "code", reason(err))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *collector) ready(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, row := range c.replay {
		if row.validate(now, c.maxAge) == nil {
			return true
		}
	}
	for _, row := range c.cache {
		if _, err := row.forTarget("", "", now, c.maxAge); err == nil {
			return true
		}
		if _, err := row.forTarget(row.Quote, "quote", now, c.maxAge); err == nil {
			return true
		}
	}
	return false
}
