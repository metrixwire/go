package metrixwire

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// skipKey marks the SDK's own ingest requests so the outbound-HTTP
// instrumentation never records them.
type skipKey struct{}

// transport batches finished traces and flushes them to the ingest endpoint on
// a background goroutine. A dead or slow MetrixWire API can never block or
// crash the host app: the queue is bounded (drop-oldest), sends use a short
// timeout, and every error is swallowed.
type transport struct {
	cfg    config
	queue  chan *trace
	full   chan struct{} // a batch is ready: flush before the interval ends
	client *http.Client
	once   sync.Once
	sendMu sync.Mutex
}

func newTransport(cfg config) *transport {
	return &transport{
		cfg:    cfg,
		queue:  make(chan *trace, queueSize),
		full:   make(chan struct{}, 1),
		client: &http.Client{Timeout: sendTimeout},
	}
}

func (tp *transport) enqueue(t *trace) {
	if tp == nil || !tp.cfg.enabled || t == nil {
		return
	}
	tp.once.Do(func() { go tp.loop() })
	for {
		select {
		case tp.queue <- t:
			if len(tp.queue) >= maxBatch {
				select {
				case tp.full <- struct{}{}:
				default:
				}
			}
			return
		default:
			// Full: drop the oldest so monitoring never back-pressures the app.
			select {
			case <-tp.queue:
			default:
			}
		}
	}
}

// loop sends every flush interval, or as soon as a batch is ready. Traces
// stay in the queue until they are sent, so flush (on exit) sees all of them.
func (tp *transport) loop() {
	defer func() { recover() }()
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-tp.full:
		}
		tp.flush(0)
	}
}

func (tp *transport) drain(batch []*trace) []*trace {
	for len(batch) < maxBatch {
		select {
		case t := <-tp.queue:
			batch = append(batch, t)
		default:
			return batch
		}
	}
	return batch
}

// flush synchronously sends whatever is queued. limit bounds the total time
// (0 = no bound): right before the process exits (os.Exit, a crash in a server
// that does not recover panics) a dead endpoint must not hold the exit up.
func (tp *transport) flush(limit time.Duration) {
	if tp == nil || !tp.cfg.enabled {
		return
	}
	defer func() { recover() }()
	var deadline time.Time
	if limit > 0 {
		deadline = time.Now().Add(limit)
	}
	for {
		batch := tp.drain(make([]*trace, 0, maxBatch))
		if len(batch) == 0 {
			return
		}
		if !tp.send(batch, deadline) {
			return
		}
	}
}

// send posts one batch; it reports false when the deadline has passed.
func (tp *transport) send(batch []*trace, deadline time.Time) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	tp.sendMu.Lock()
	defer tp.sendMu.Unlock()
	payload := make([]map[string]any, 0, len(batch))
	for _, t := range batch {
		payload = append(payload, t.toMap())
	}
	envelope := map[string]any{"traces": payload}
	if tp.cfg.environment != "" {
		envelope["environment"] = tp.cfg.environment
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return true
	}
	timeout := sendTimeout
	if !deadline.IsZero() {
		if timeout = time.Until(deadline); timeout <= 0 {
			return false
		}
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), skipKey{}, true), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tp.cfg.endpoint, bytes.NewReader(body))
	if err != nil {
		return true
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", tp.cfg.apiKey)
	resp, err := tp.client.Do(req)
	if err != nil {
		return true
	}
	resp.Body.Close()
	return true
}
