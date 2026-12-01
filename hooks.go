package metrixwire

import (
	"context"
	"time"

	"github.com/metrixwire/go/hook"
)

// hookImpl serves the code metrixwire-go injects into frameworks.
type hookImpl struct{}

func installHooks() { hook.Set(hookImpl{}) }

func (hookImpl) SetRoute(ctx context.Context, route string) { traceFrom(ctx).setRoute(route) }

func (hookImpl) Panic(ctx context.Context, v any, stack []byte) { traceFrom(ctx).setPanic(v, stack) }

func (hookImpl) Start(ctx context.Context, method string) (context.Context, any) {
	if !enabled() || ctxTrace(ctx) != nil {
		return ctx, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	t := newTrace(method)
	t.gid = bindGoroutine(t)
	return withTrace(ctx, t), t
}

func (hookImpl) Finish(v any, route string, status int, responseBytes int64, failed bool) {
	t, ok := v.(*trace)
	if !ok {
		return
	}
	unbindGoroutine(t.gid)
	t.finish(finishInfo{route: route, status: status, responseBytes: responseBytes, failed: failed})
}

func (hookImpl) Flush() { sdk.transport.flush(exitFlushLimit) }

func (hookImpl) Traced(ctx context.Context) bool { return traceFrom(ctx) != nil }

func (hookImpl) InSQL(ctx context.Context) bool { return ctx != nil && ctx.Value(inSQLKey{}) != nil }

func (hookImpl) Source() string { return sourceLocation() }

func (hookImpl) Query(ctx context.Context, sql string, start time.Time, d time.Duration, rows int64, source string) {
	recordQuery(traceFrom(ctx), sql, start, d, source, rows)
}

func (hookImpl) Transaction(ctx context.Context, start time.Time, source string) {
	recordTx(traceFrom(ctx), start, source)
}

func (hookImpl) Cache(ctx context.Context, op, key string, start time.Time, d time.Duration, hit int, source string) {
	t := traceFrom(ctx)
	if t == nil {
		return
	}
	meta := map[string]any{"kind": "cache", "op": op}
	if key != "" {
		if len(key) > 128 {
			key = key[:128]
		}
		meta["key"] = key
	}
	if hit >= 0 {
		meta["hit"] = hit == 1
	}
	t.addSpan(span{typ: "custom", desc: "redis " + op, start: start, duration: d, source: source, meta: meta})
}

// beforeExit is installed into os.Exit by metrixwire-go so traces queued in
// the last few seconds are not lost (log.Fatal, an explicit os.Exit).
func beforeExit() { sdk.transport.flush(exitFlushLimit) }
