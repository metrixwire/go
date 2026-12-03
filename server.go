package metrixwire

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
)

// Wrap returns h with request tracing. It is only needed when the build does
// not go through metrixwire-go, which hooks every net/http server on its own
// (http.ListenAndServe, gin.Run, echo.Start, …). Wrapping twice is harmless.
func Wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveHTTP(w, r, h.ServeHTTP)
	})
}

// serveHTTP traces one request served by net/http. It is installed into the
// standard library's server by metrixwire-go, and used by Wrap.
func serveHTTP(w http.ResponseWriter, r *http.Request, next func(http.ResponseWriter, *http.Request)) {
	if !enabled() || ctxTrace(r.Context()) != nil {
		next(w, r)
		return
	}
	t := newTrace(r.Method)
	if sdk.cfg.visitor {
		t.visitor = visitorFromRequest(r)
	}
	r = r.WithContext(withTrace(r.Context(), t))
	rw := &responseWriter{ResponseWriter: w}
	gid := bindGoroutine(t)
	defer func() {
		unbindGoroutine(gid)
		rec := recover()
		if rec != nil && rec != http.ErrAbortHandler {
			t.setPanic(rec, debug.Stack())
			if !rw.wroteHeader {
				rw.status = http.StatusInternalServerError
			}
		}
		status := rw.status
		if status == 0 {
			status = http.StatusOK
		}
		t.finish(finishInfo{route: routeOf(r), status: status, responseBytes: rw.bytes})
		if rec != nil {
			panic(rec) // keep net/http's own behavior (log + close the connection)
		}
	}()
	next(rw, r)
}

// routeOf prefers the pattern http.ServeMux matched (Go 1.22+), so requests to
// /users/1 and /users/2 aggregate as "GET /users/{id}".
func routeOf(r *http.Request) string {
	if p := r.Pattern; p != "" {
		if i := strings.IndexByte(p, ' '); i > 0 && strings.ToUpper(p[:i]) == p[:i] {
			return p
		}
		return r.Method + " " + p
	}
	path := r.URL.Path
	if path == "" {
		path = "/"
	}
	return r.Method + " " + path
}

// responseWriter records the status and body size. It keeps Flush and Hijack
// working, and exposes Unwrap for http.ResponseController.
type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	bytes       int64
}

func (w *responseWriter) WriteHeader(code int) {
	if !w.wroteHeader && code >= 200 {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *responseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("metrixwire: underlying ResponseWriter does not support hijacking")
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
