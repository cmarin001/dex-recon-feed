package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"
)

type capture struct {
	mu        sync.Mutex
	file      *os.File
	remaining int64
}

func (c *capture) write(row observation) {
	data, err := json.Marshal(row)
	if err != nil {
		return
	}
	line := append(data, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	if int64(len(line)) > c.remaining {
		return
	}
	if _, err := c.file.Write(line); err != nil {
		c.remaining = 0
		slog.Warn("capture_write_failed")
		return
	}
	c.remaining -= int64(len(line))
}

func (c *capture) close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remaining = 0
	return c.file.Close()
}

func readReplay(file *os.File, limit int64, capacity int) (map[string]observation, error) {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("replay must be a bounded regular file")
	}
	rows := make(map[string]observation)
	scanner := bufio.NewScanner(io.LimitReader(file, limit+1))
	scanner.Buffer(make([]byte, 4096), 8192)
	var size int64
	for scanner.Scan() {
		size += int64(len(scanner.Bytes()) + 1)
		if size > limit+1 {
			return nil, errors.New("replay byte limit exceeded")
		}
		var row observation
		if json.Unmarshal(scanner.Bytes(), &row) != nil ||
			row.validate(row.Collected, time.Duration(1<<63-1)) != nil ||
			row.Freshness != expectedFreshness(row) {
			return nil, errors.New("invalid v1 capture record")
		}
		key := row.Pool + ":" + row.Side
		prior, exists := rows[key]
		if !exists && len(rows) >= capacity*2 {
			return nil, errors.New("replay row capacity exceeded")
		}
		if !exists || row.Collected.After(prior.Collected) {
			rows[key] = row
		}
	}
	return rows, scanner.Err()
}

func expectedFreshness(row observation) string {
	if row.ProviderObserved == nil {
		return "retrieval_only"
	}
	return "provider_timestamped"
}
