package metrixwire

import (
	"net/http"
	"time"
)

// roundTripper records an http_call span for every outbound request made
// while a trace is active.
type roundTripper struct{ base http.RoundTripper }

// wrapRoundTripper is installed into http.Client's send path by metrixwire-go,
// so every client is covered, whatever transport it was built with.
func wrapRoundTripper(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if _, ok := rt.(*roundTripper); ok {
		return rt
	}
	return &roundTripper{base: rt}
}

// installDefaultTransport covers clients that use http.DefaultTransport when
// the build did not go through metrixwire-go.
func installDefaultTransport() {
	if _, ok := http.DefaultTransport.(*roundTripper); !ok {
		http.DefaultTransport = &roundTripper{base: http.DefaultTransport}
	}
}

func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if ctx.Value(skipKey{}) != nil {
		return rt.base.RoundTrip(req)
	}
	t := traceFrom(ctx)
	if t == nil {
		return rt.base.RoundTrip(req)
	}
	src := sourceLocation()
	start := time.Now()
	resp, err := rt.base.RoundTrip(req)
	d := time.Since(start)
	func() {
		defer func() { recover() }()
		u := *req.URL
		u.RawQuery, u.Fragment, u.User = "", "", nil
		var meta map[string]any
		if resp != nil {
			meta = map[string]any{"statusCode": resp.StatusCode}
		}
		method := req.Method
		if method == "" {
			method = http.MethodGet
		}
		t.addSpan(span{typ: "http_call", desc: method + " " + u.String(), start: start, duration: d, source: src, meta: meta})
	}()
	return resp, err
}
