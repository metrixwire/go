package metrixwire

import (
	"fmt"
	"math"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"time"
)

// span is one unit of work within a trace: db_query | http_call | custom.
type span struct {
	typ      string
	desc     string
	start    time.Time
	duration time.Duration
	source   string
	meta     map[string]any
}

// trace is one request (or gRPC call). Spans are appended from whatever
// goroutine runs the query, so everything is guarded by a mutex.
type trace struct {
	mu         sync.Mutex
	method     string
	route      string
	start      time.Time
	startAlloc uint64
	spans      []span
	exception  map[string]any
	finished   bool
	info       finishInfo
	gid        uint64         // goroutine bound by a hook.Start entry point
	visitor    map[string]any // raw request facts; the collector turns them into visitor info
}

func newTrace(method string) *trace {
	return &trace{method: method, start: time.Now(), startAlloc: heapAllocBytes()}
}

func (t *trace) addSpan(s span) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.finished && len(t.spans) < maxSpans {
		t.spans = append(t.spans, s)
	}
	t.mu.Unlock()
}

// setRoute keeps the first route a framework reports: the innermost router
// finishes first and knows the full pattern (chi sub-routers, Fiber's next()).
func (t *trace) setRoute(route string) {
	if t == nil || route == "" {
		return
	}
	t.mu.Lock()
	if t.route == "" {
		t.route = route
	}
	t.mu.Unlock()
}

func (t *trace) setPanic(v any, stack []byte) {
	if t == nil || v == nil {
		return
	}
	typ, msg := panicType(v), fmt.Sprint(v)
	if err, ok := v.(error); ok {
		msg = err.Error()
	}
	exc := map[string]any{"type": typ, "message": msg, "stack": formatStack(typ, msg, stack)}
	t.mu.Lock()
	if t.exception == nil {
		t.exception = exc
	}
	t.mu.Unlock()
}

// panicType names the panic value: its Go type, except for the anonymous
// error types of errors.New / fmt.Errorf and plain values, which read better
// as "panic", and the runtime's own errors ("runtime.Error").
func panicType(v any) string {
	if _, ok := v.(runtime.Error); ok {
		return "runtime.Error"
	}
	typ := fmt.Sprintf("%T", v)
	switch typ {
	case "*errors.errorString", "*fmt.wrapError", "*fmt.wrapErrors", "*errors.joinError", "string":
		return "panic"
	}
	if _, ok := v.(error); !ok {
		return "panic"
	}
	return typ
}

// finishInfo is what the entry point knows once the response is done.
type finishInfo struct {
	route         string // fallback route when no framework reported one
	status        int
	responseBytes int64
	failed        bool // the request errored without an HTTP status (gRPC)

	end      time.Time
	memoryMb int64
}

// finish closes the trace and hands it to the transport. Safe to call once.
func (t *trace) finish(info finishInfo) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.finished {
		t.mu.Unlock()
		return
	}
	t.finished = true
	if t.route == "" {
		t.route = info.route
	}
	info.end = time.Now()
	if end := heapAllocBytes(); end > t.startAlloc {
		info.memoryMb = int64(math.Round(float64(end-t.startAlloc) / (1024 * 1024)))
	}
	t.info = info
	t.mu.Unlock()
	sdk.transport.enqueue(t)
}

func (t *trace) toMap() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	info := t.info
	duration := info.end.Sub(t.start)
	status := "success"
	if info.status >= 500 || info.failed || t.exception != nil {
		status = "error"
	}
	spans := make([]map[string]any, 0, len(t.spans))
	for _, s := range t.spans {
		m := map[string]any{
			"type":        s.typ,
			"description": s.desc,
			"startedAt":   iso(s.start),
			"durationMs":  ms(s.duration),
		}
		if s.source != "" {
			m["sourceLocation"] = s.source
		}
		if len(s.meta) > 0 {
			m["meta"] = s.meta
		}
		spans = append(spans, m)
	}
	meta := map[string]any{}
	if info.status > 0 {
		meta["statusCode"] = info.status
	}
	if mb := info.memoryMb; mb > 0 {
		meta["memoryMb"] = mb
	}
	if info.responseBytes > 0 {
		meta["responseBytes"] = info.responseBytes
	}
	if t.exception != nil {
		meta["exception"] = t.exception
	}
	if t.visitor != nil {
		meta["visitor"] = t.visitor
	}
	out := map[string]any{
		"route":      t.route,
		"method":     t.method,
		"startedAt":  iso(t.start),
		"durationMs": ms(duration),
		"status":     status,
		"spans":      spans,
	}
	if len(meta) > 0 {
		out["meta"] = meta
	}
	return out
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func ms(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return int64(math.Round(float64(d) / float64(time.Millisecond)))
}

var allocSample = []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
var allocMu sync.Mutex

// heapAllocBytes is the cumulative bytes allocated on the heap. Unlike
// runtime.ReadMemStats it does not stop the world, so it is cheap per request,
// and a GC mid-request cannot hide the allocation.
func heapAllocBytes() uint64 {
	allocMu.Lock()
	defer allocMu.Unlock()
	metrics.Read(allocSample)
	if allocSample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return allocSample[0].Value.Uint64()
}

// formatStack turns a runtime/debug stack into "at function (file:line)"
// frames starting at the panic site: frames above the first panic() call are
// the recovery machinery (net/http, a framework's recover middleware, the SDK).
func formatStack(typ, msg string, stack []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stack)), "\n")
	type frame struct{ name, loc string }
	var frames []frame
	for i := 1; i+1 < len(lines); i += 2 {
		name := strings.TrimSpace(lines[i])
		if j := strings.LastIndex(name, "("); j > 0 {
			name = name[:j]
		}
		loc := strings.TrimSpace(lines[i+1])
		if j := strings.LastIndex(loc, " +0x"); j > 0 {
			loc = loc[:j]
		}
		frames = append(frames, frame{name, loc})
	}
	for i, f := range frames {
		if f.name == "panic" {
			frames = frames[i+1:]
			break
		}
	}
	var b strings.Builder
	b.WriteString(typ + ": " + msg)
	n := 0
	for _, f := range frames {
		if n == 8 {
			break
		}
		if f.name == "panic" || strings.HasPrefix(f.name, "runtime.") || strings.HasPrefix(f.name, "created by ") ||
			strings.HasPrefix(f.name, modulePath+".") || strings.HasPrefix(f.name, modulePath+"/") ||
			strings.Contains(f.loc, "zz_metrixwire_") || isSDKFile(f.loc) {
			continue
		}
		b.WriteString("\n    at " + f.name + " (" + f.loc + ")")
		n++
	}
	return b.String()
}

// sdkDir is the SDK's source directory, so frames of SDK code inlined into a
// caller (named after the caller) are recognized by their file.
var sdkDir = func() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	return file[:strings.LastIndex(file, "/")+1]
}()

func isSDKFile(loc string) bool {
	if sdkDir == "" || !strings.HasPrefix(loc, sdkDir) {
		return false
	}
	rest := loc[len(sdkDir):]
	return !strings.Contains(rest, "/") && !strings.Contains(rest, "_test.go")
}
