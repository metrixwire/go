package metrixwire

import (
	"context"
	"runtime"
	"strconv"
	"sync"
)

type traceKey struct{}

// fastKey is the user-value key Fiber/fasthttp handlers carry the trace under:
// fasthttp's RequestCtx is a context.Context whose Value only resolves string keys.
const fastKey = "metrixwire.trace"

// byGoroutine maps the goroutine serving a request to its trace, so a query run
// without a request context (db.Query instead of db.QueryContext) still lands
// on the right trace.
var byGoroutine sync.Map // uint64 -> *trace

func withTrace(ctx context.Context, t *trace) context.Context {
	return context.WithValue(ctx, traceKey{}, t)
}

// traceFrom returns the trace the context carries, falling back to the trace
// bound to the current goroutine.
func traceFrom(ctx context.Context) *trace {
	if ctx != nil {
		if t, ok := ctx.Value(traceKey{}).(*trace); ok {
			return t
		}
		if t, ok := ctx.Value(fastKey).(*trace); ok {
			return t
		}
	}
	if v, ok := byGoroutine.Load(goroutineID()); ok {
		return v.(*trace)
	}
	return nil
}

// ctxTrace is traceFrom without the goroutine fallback.
func ctxTrace(ctx context.Context) *trace {
	if ctx == nil {
		return nil
	}
	if t, ok := ctx.Value(traceKey{}).(*trace); ok {
		return t
	}
	t, _ := ctx.Value(fastKey).(*trace)
	return t
}

func bindGoroutine(t *trace) uint64 {
	id := goroutineID()
	if id != 0 {
		byGoroutine.Store(id, t)
	}
	return id
}

func unbindGoroutine(id uint64) {
	if id != 0 {
		byGoroutine.Delete(id)
	}
}

// goroutineID parses the id from the "goroutine N [" header of the stack.
func goroutineID() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	const prefix = "goroutine "
	if len(b) <= len(prefix) {
		return 0
	}
	b = b[len(prefix):]
	n := 0
	for n < len(b) && b[n] >= '0' && b[n] <= '9' {
		n++
	}
	id, _ := strconv.ParseUint(string(b[:n]), 10, 64)
	return id
}
