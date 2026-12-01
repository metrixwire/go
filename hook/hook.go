// Package hook is the bridge between code metrixwire-go injects into
// frameworks at build time (Gin, Echo, chi, Fiber, gRPC, pgx, go-redis) and
// the SDK. It is not an API: application code never calls it.
package hook

import (
	"context"
	"time"
)

// Impl is provided by the SDK package once it is initialized.
type Impl interface {
	SetRoute(ctx context.Context, route string)
	Panic(ctx context.Context, v any, stack []byte)
	Start(ctx context.Context, method string) (context.Context, any)
	Finish(trace any, route string, status int, responseBytes int64, failed bool)
	Flush()
	Traced(ctx context.Context) bool
	InSQL(ctx context.Context) bool
	Source() string
	Query(ctx context.Context, sql string, start time.Time, d time.Duration, rows int64, source string)
	Transaction(ctx context.Context, start time.Time, source string)
	Cache(ctx context.Context, op, key string, start time.Time, d time.Duration, hit int, source string)
}

var impl Impl

// Set is called by the SDK package's init.
func Set(i Impl) { impl = i }

func SetRoute(ctx context.Context, route string) {
	if impl != nil && ctx != nil {
		impl.SetRoute(ctx, route)
	}
}

func Panic(ctx context.Context, v any, stack []byte) {
	if impl != nil {
		impl.Panic(ctx, v, stack)
	}
}

// Start opens a trace for a request served outside net/http. The returned
// trace token is passed back to Finish; nil means tracing is off.
func Start(ctx context.Context, method string) (context.Context, any) {
	if impl == nil {
		return ctx, nil
	}
	return impl.Start(ctx, method)
}

func Finish(trace any, route string, status int, responseBytes int64, failed bool) {
	if impl != nil && trace != nil {
		impl.Finish(trace, route, status, responseBytes, failed)
	}
}

// Flush sends queued traces synchronously, before a crash takes the process down.
func Flush() {
	if impl != nil {
		impl.Flush()
	}
}

// Traced reports whether ctx (or the current goroutine) carries a trace.
func Traced(ctx context.Context) bool { return impl != nil && impl.Traced(ctx) }

// InSQL reports whether database/sql is already tracing this call.
func InSQL(ctx context.Context) bool { return impl != nil && impl.InSQL(ctx) }

func Source() string {
	if impl == nil {
		return ""
	}
	return impl.Source()
}

func Query(ctx context.Context, sql string, start time.Time, d time.Duration, rows int64, source string) {
	if impl != nil {
		impl.Query(ctx, sql, start, d, rows, source)
	}
}

func Transaction(ctx context.Context, start time.Time, source string) {
	if impl != nil {
		impl.Transaction(ctx, start, source)
	}
}

// Cache records a cache command; hit is 1 (hit), 0 (miss) or -1 (not a read).
func Cache(ctx context.Context, op, key string, start time.Time, d time.Duration, hit int, source string) {
	if impl != nil {
		impl.Cache(ctx, op, key, start, d, hit, source)
	}
}
