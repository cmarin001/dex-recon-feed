package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}
type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code int `json:"code"`
	} `json:"error"`
	Method string `json:"method"`
	Params struct {
		Subscription string          `json:"subscription"`
		Result       json.RawMessage `json:"result"`
	} `json:"params"`
}

var (
	errDenied    = errors.New("rpc_access_denied")
	errCooldown  = errors.New("rpc_cooldown")
	errTransport = errors.New("rpc_transport")
	errPayload   = errors.New("rpc_payload")
	errMethod    = errors.New("rpc_method")
)

func newHTTP() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type caller interface {
	call(context.Context, string, []any, any) error
}

// Meter reserves quota before HTTP or streaming delivery. A nonzero status
// records the outcome for the relevant scope.
type Meter interface {
	Request(method string) error
	StreamBytes(int64) error
	Result(scope string, status int, retry time.Duration) error
}

type rpc struct {
	meter          Meter
	url            string
	client         *http.Client
	mu             sync.Mutex
	next, cooldown time.Time
	interval       time.Duration
}

func retryAfter(value string, now time.Time) time.Time {
	const longest = int64(1<<63-1) / int64(time.Second)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		return now.Add(max(time.Second, time.Duration(min(seconds, longest))*time.Second))
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at
	}
	return now.Add(time.Minute)
}

func (r *rpc) blockedUntil() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cooldown
}

func (r *rpc) call(ctx context.Context, method string, args []any, out any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Now().Before(r.cooldown) {
		return errCooldown
	}
	if err := pause(ctx, time.Until(r.next)); err != nil {
		return err
	}
	r.next = time.Now().Add(r.interval)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	body, err := json.Marshal(request{"2.0", 1, method, args})
	if err != nil {
		return errPayload
	}
	req, err := http.NewRequestWithContext(ctx, "POST", r.url, bytes.NewReader(body))
	if err != nil {
		return errTransport
	}
	req.Header.Set("Content-Type", "application/json")
	if r.meter != nil {
		if err = r.meter.Request(method); err != nil {
			return errCooldown
		}
	}
	res, err := r.client.Do(req)
	if err != nil {
		return errTransport
	}
	defer res.Body.Close()
	if r.meter != nil {
		retry := time.Duration(0)
		if res.StatusCode == 429 {
			retry = time.Until(retryAfter(res.Header.Get("Retry-After"), time.Now()))
		}
		if err = r.meter.Result("alchemy.rpc", res.StatusCode, retry); err != nil {
			return errCooldown
		}
	}
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errDenied
	case http.StatusTooManyRequests:
		r.cooldown = retryAfter(res.Header.Get("Retry-After"), time.Now())
		return errCooldown
	case http.StatusOK:
	default:
		return errTransport
	}
	const maxBody = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	var reply response
	if err != nil || len(raw) > maxBody || json.Unmarshal(raw, &reply) != nil || reply.JSONRPC != "2.0" || reply.ID != 1 {
		return errPayload
	}
	if reply.Error != nil {
		if reply.Error.Code == 429 {
			r.cooldown = time.Now().Add(time.Minute)
			return errCooldown
		}
		return errMethod
	}
	if len(reply.Result) == 0 || bytes.Equal(reply.Result, []byte("null")) || json.Unmarshal(reply.Result, out) != nil {
		return errPayload
	}
	return nil
}

func pause(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func subscribe(ctx context.Context, ws *websocket.Conn, id int, method string, args []any, out any, receive func(context.Context) ([]byte, error)) error {
	data, err := json.Marshal(request{"2.0", id, method, args})
	if err != nil {
		return errPayload
	}
	if err = ws.Write(ctx, websocket.MessageText, data); err != nil {
		return errTransport
	}
	// Subscriptions created earlier may produce notifications while the next ack is pending.
	// The subsequent HTTP synchronization covers this interval.
	for {
		data, err = receive(ctx)
		if err != nil {
			return errTransport
		}
		var reply response
		if json.Unmarshal(data, &reply) != nil {
			return errPayload
		}
		if reply.Method == "eth_subscription" {
			continue
		}
		if reply.ID != id || reply.JSONRPC != "2.0" {
			return errPayload
		}
		if reply.Error != nil {
			if reply.Error.Code == 429 {
				return errCooldown
			}
			return errMethod
		}
		if len(reply.Result) == 0 || bytes.Equal(reply.Result, []byte("null")) || json.Unmarshal(reply.Result, out) != nil {
			return errPayload
		}
		return nil
	}
}
