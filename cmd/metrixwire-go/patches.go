package main

// A patch instruments one package at build time. Each listed function is
// renamed to mwOrig_<name> in place (nothing else in the file changes, so line
// numbers stay intact) and the added file declares a wrapper under the
// original name. A patch applies only if every function is found with exactly
// the expected signature; otherwise the package is left untouched, so a
// library release that changes an internal never breaks the build.
type patch struct {
	pkg   string
	funcs []fn
	file  string
	// std names the SDK hook the wiring file installs for a standard-library
	// patch; third-party patches call github.com/metrixwire/go/hook instead.
	std string
}

// fn identifies a function by receiver type (empty for plain functions), name
// and the source form of its parameter and result types.
type fn struct {
	recv, name string
	params     []string
	results    []string
}

const hookImport = `mwhook "github.com/metrixwire/go/hook"`

var patches = []patch{
	{
		pkg: "net/http",
		std: "server",
		funcs: []fn{
			{recv: "serverHandler", name: "ServeHTTP", params: []string{"ResponseWriter", "*Request"}},
		},
		file: `package http

// MetrixWireServe is set by the MetrixWire SDK. It wraps every request served.
var MetrixWireServe func(ResponseWriter, *Request, func(ResponseWriter, *Request))

func (sh serverHandler) ServeHTTP(rw ResponseWriter, req *Request) {
	if h := MetrixWireServe; h != nil {
		h(rw, req, sh.mwOrig_ServeHTTP)
		return
	}
	sh.mwOrig_ServeHTTP(rw, req)
}
`,
	},
	{
		pkg: "net/http",
		std: "client",
		funcs: []fn{
			{name: "send", params: []string{"*Request", "RoundTripper", "time.Time"}, results: []string{"*Response", "func() bool", "error"}},
		},
		file: `package http

import mwtime "time"

// MetrixWireRoundTripper is set by the MetrixWire SDK. It wraps the transport
// of every client request.
var MetrixWireRoundTripper func(RoundTripper) RoundTripper

func send(ireq *Request, rt RoundTripper, deadline mwtime.Time) (*Response, func() bool, error) {
	if w := MetrixWireRoundTripper; w != nil && rt != nil {
		rt = w(rt)
	}
	return mwOrig_send(ireq, rt, deadline)
}
`,
	},
	{
		pkg: "database/sql",
		std: "sql",
		funcs: []fn{
			{name: "OpenDB", params: []string{"driver.Connector"}, results: []string{"*DB"}},
		},
		file: `package sql

import mwdriver "database/sql/driver"

// MetrixWireWrapConnector is set by the MetrixWire SDK. sql.Open funnels
// into OpenDB, so this covers every database/sql user (GORM, sqlx, ent, …).
var MetrixWireWrapConnector func(mwdriver.Connector) mwdriver.Connector

func OpenDB(c mwdriver.Connector) *DB {
	if w := MetrixWireWrapConnector; w != nil && c != nil {
		c = w(c)
	}
	return mwOrig_OpenDB(c)
}
`,
	},
	{
		pkg: "os",
		std: "exit",
		funcs: []fn{
			{name: "Exit", params: []string{"int"}},
		},
		file: `package os

// MetrixWireBeforeExit is set by the MetrixWire SDK to flush queued traces.
var MetrixWireBeforeExit func()

func Exit(code int) {
	if f := MetrixWireBeforeExit; f != nil {
		f()
	}
	mwOrig_Exit(code)
}
`,
	},
	{
		pkg: "github.com/gin-gonic/gin",
		funcs: []fn{
			{recv: "Engine", name: "handleHTTPRequest", params: []string{"*Context"}},
			{name: "CustomRecoveryWithWriter", params: []string{"io.Writer", "RecoveryFunc"}, results: []string{"HandlerFunc"}},
		},
		file: `package gin

import (
	mwio "io"
	mwdebug "runtime/debug"

	` + hookImport + `
)

func (engine *Engine) handleHTTPRequest(c *Context) {
	engine.mwOrig_handleHTTPRequest(c)
	if p := c.FullPath(); p != "" && c.Request != nil {
		mwhook.SetRoute(c.Request.Context(), c.Request.Method+" "+p)
	}
}

func CustomRecoveryWithWriter(out mwio.Writer, handle RecoveryFunc) HandlerFunc {
	return mwOrig_CustomRecoveryWithWriter(out, func(c *Context, err any) {
		if c.Request != nil {
			mwhook.Panic(c.Request.Context(), err, mwdebug.Stack())
		}
		if handle != nil {
			handle(c, err)
		}
	})
}
`,
	},
	{
		pkg: "github.com/labstack/echo/v4",
		funcs: []fn{
			{recv: "Router", name: "Find", params: []string{"string", "string", "Context"}},
		},
		file: `package echo

import ` + hookImport + `

func (r *Router) Find(method, path string, c Context) {
	r.mwOrig_Find(method, path, c)
	if p := c.Path(); p != "" && c.Request() != nil {
		mwhook.SetRoute(c.Request().Context(), method+" "+p)
	}
}
`,
	},
	{
		pkg: "github.com/labstack/echo/v4/middleware",
		funcs: []fn{
			{name: "RecoverWithConfig", params: []string{"RecoverConfig"}, results: []string{"echo.MiddlewareFunc"}},
		},
		file: `package middleware

import (
	mwhttp "net/http"
	mwdebug "runtime/debug"

	mwecho "github.com/labstack/echo/v4"
	` + hookImport + `
)

// RecoverWithConfig records the panic just inside echo's recover, then lets
// it handle the panic exactly as before.
func RecoverWithConfig(config RecoverConfig) mwecho.MiddlewareFunc {
	recoverMW := mwOrig_RecoverWithConfig(config)
	return func(next mwecho.HandlerFunc) mwecho.HandlerFunc {
		return recoverMW(func(c mwecho.Context) error {
			defer func() {
				if r := recover(); r != nil {
					if r != mwhttp.ErrAbortHandler && c.Request() != nil {
						mwhook.Panic(c.Request().Context(), r, mwdebug.Stack())
					}
					panic(r)
				}
			}()
			return next(c)
		})
	}
}
`,
	},
	{
		pkg: "github.com/go-chi/chi/v5",
		funcs: []fn{
			{recv: "Mux", name: "routeHTTP", params: []string{"http.ResponseWriter", "*http.Request"}},
		},
		file: `package chi

import (
	mwhttp "net/http"

	` + hookImport + `
)

func (mx *Mux) routeHTTP(w mwhttp.ResponseWriter, r *mwhttp.Request) {
	mx.mwOrig_routeHTTP(w, r)
	if rc := RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" {
			mwhook.SetRoute(r.Context(), r.Method+" "+p)
		}
	}
}
`,
	},
	{
		pkg: "github.com/go-chi/chi/v5/middleware",
		funcs: []fn{
			{name: "Recoverer", params: []string{"http.Handler"}, results: []string{"http.Handler"}},
		},
		file: `package middleware

import (
	mwhttp "net/http"
	mwdebug "runtime/debug"

	` + hookImport + `
)

// Recoverer records the panic just inside chi's recoverer, then lets it
// handle the panic exactly as before.
func Recoverer(next mwhttp.Handler) mwhttp.Handler {
	return mwOrig_Recoverer(mwhttp.HandlerFunc(func(w mwhttp.ResponseWriter, r *mwhttp.Request) {
		defer func() {
			if rv := recover(); rv != nil {
				if rv != mwhttp.ErrAbortHandler {
					mwhook.Panic(r.Context(), rv, mwdebug.Stack())
				}
				panic(rv)
			}
		}()
		next.ServeHTTP(w, r)
	}))
}
`,
	},
	{
		pkg: "github.com/gofiber/fiber/v2",
		funcs: []fn{
			{recv: "App", name: "handler", params: []string{"*fasthttp.RequestCtx"}},
			{recv: "App", name: "next", params: []string{"*Ctx"}, results: []string{"bool", "error"}},
		},
		file: `package fiber

import (
	mwdebug "runtime/debug"

	mwfasthttp "github.com/valyala/fasthttp"
	` + hookImport + `
)

func (app *App) handler(rctx *mwfasthttp.RequestCtx) {
	ctx, tok := mwhook.Start(nil, string(rctx.Method()))
	if tok == nil {
		app.mwOrig_handler(rctx)
		return
	}
	// fasthttp's RequestCtx is the context Fiber hands out (c.Context()).
	rctx.SetUserValue("metrixwire.trace", tok)
	done := false
	defer func() {
		var rec any
		if !done {
			if rec = recover(); rec != nil {
				mwhook.Panic(ctx, rec, mwdebug.Stack())
			}
		}
		status := rctx.Response.StatusCode()
		if rec != nil {
			status = 500
		}
		mwhook.Finish(tok, string(rctx.Method())+" "+string(rctx.Path()), status, int64(len(rctx.Response.Body())), false)
		if rec != nil {
			// fasthttp does not recover panics: the process is about to crash.
			mwhook.Flush()
			panic(rec)
		}
	}()
	app.mwOrig_handler(rctx)
	done = true
}

func (app *App) next(c *Ctx) (bool, error) {
	match, err := app.mwOrig_next(c)
	if match && c.route != nil {
		mwhook.SetRoute(c.Context(), c.Method()+" "+c.route.Path)
	}
	return match, err
}
`,
	},
	{
		pkg: "github.com/gofiber/fiber/v2/middleware/recover",
		funcs: []fn{
			{name: "New", params: []string{"...Config"}, results: []string{"fiber.Handler"}},
		},
		file: `package recover

import (
	mwdebug "runtime/debug"

	mwfiber "github.com/gofiber/fiber/v2"
	` + hookImport + `
)

// New records the panic through the stack-trace callback, which runs inside
// the middleware's recover, and keeps the configured behavior otherwise.
func New(config ...Config) mwfiber.Handler {
	cfg := configDefault(config...)
	userEnabled, userHandler := cfg.EnableStackTrace, cfg.StackTraceHandler
	cfg.EnableStackTrace = true
	cfg.StackTraceHandler = func(c *mwfiber.Ctx, e interface{}) {
		mwhook.Panic(c.Context(), e, mwdebug.Stack())
		if userEnabled && userHandler != nil {
			userHandler(c, e)
		}
	}
	return mwOrig_New(cfg)
}
`,
	},
	{
		pkg: "github.com/jackc/pgx/v5",
		funcs: []fn{
			{name: "ConnectConfig", params: []string{"context.Context", "*ConnConfig"}, results: []string{"*Conn", "error"}},
		},
		file: `package pgx

import (
	mwcontext "context"
	mwstrings "strings"
	mwsync "sync"
	mwtime "time"

	` + hookImport + `
)

// ConnectConfig installs the MetrixWire query tracer when the application has
// not configured a tracer of its own (pgxpool and pgx's stdlib connect here).
func ConnectConfig(ctx mwcontext.Context, connConfig *ConnConfig) (*Conn, error) {
	if connConfig != nil && connConfig.Tracer == nil {
		connConfig = connConfig.Copy()
		connConfig.Tracer = mwTracer{}
	}
	return mwOrig_ConnectConfig(ctx, connConfig)
}

type mwTracer struct{}

type mwQueryKey struct{}

type mwQuery struct {
	sql    string
	start  mwtime.Time
	source string
}

var mwTxStart mwsync.Map // *Conn -> mwQuery of the BEGIN

func (mwTracer) TraceQueryStart(ctx mwcontext.Context, conn *Conn, data TraceQueryStartData) mwcontext.Context {
	if mwhook.InSQL(ctx) || !mwhook.Traced(ctx) {
		return ctx
	}
	return mwcontext.WithValue(ctx, mwQueryKey{}, &mwQuery{sql: data.SQL, start: mwtime.Now(), source: mwhook.Source()})
}

func (mwTracer) TraceQueryEnd(ctx mwcontext.Context, conn *Conn, data TraceQueryEndData) {
	q, ok := ctx.Value(mwQueryKey{}).(*mwQuery)
	if !ok {
		return
	}
	verb := mwstrings.ToLower(mwstrings.TrimSpace(q.sql))
	if i := mwstrings.IndexAny(verb, " ;"); i >= 0 {
		verb = verb[:i]
	}
	switch verb {
	case "begin":
		if data.Err == nil {
			mwTxStart.Store(conn, q)
		}
		return
	case "commit", "rollback", "end":
		if v, ok := mwTxStart.LoadAndDelete(conn); ok {
			b := v.(*mwQuery)
			mwhook.Transaction(ctx, b.start, b.source)
		}
		return
	}
	rows := int64(-1)
	if data.Err == nil && data.CommandTag.Select() {
		rows = data.CommandTag.RowsAffected()
	}
	mwhook.Query(ctx, q.sql, q.start, mwtime.Since(q.start), rows, q.source)
}
`,
	},
	{
		pkg: "github.com/redis/go-redis/v9",
		funcs: []fn{
			{name: "NewClient", params: []string{"*Options"}, results: []string{"*Client"}},
			{name: "NewClusterClient", params: []string{"*ClusterOptions"}, results: []string{"*ClusterClient"}},
			{name: "NewRing", params: []string{"*RingOptions"}, results: []string{"*Ring"}},
			{name: "NewFailoverClient", params: []string{"*FailoverOptions"}, results: []string{"*Client"}},
		},
		file: `package redis

import (
	mwcontext "context"
	mwfmt "fmt"
	mwnet "net"
	mwtime "time"

	` + hookImport + `
)

func NewClient(opt *Options) *Client {
	c := mwOrig_NewClient(opt)
	c.AddHook(mwHook{})
	return c
}

func NewClusterClient(opt *ClusterOptions) *ClusterClient {
	c := mwOrig_NewClusterClient(opt)
	c.AddHook(mwHook{})
	return c
}

func NewRing(opt *RingOptions) *Ring {
	c := mwOrig_NewRing(opt)
	c.AddHook(mwHook{})
	return c
}

func NewFailoverClient(failoverOpt *FailoverOptions) *Client {
	c := mwOrig_NewFailoverClient(failoverOpt)
	c.AddHook(mwHook{})
	return c
}

// mwKey marks a command already recorded by an outer client (a cluster or
// ring routes through per-node clients that carry the hook too).
type mwKey struct{}

type mwHook struct{}

func (mwHook) DialHook(next DialHook) DialHook {
	return func(ctx mwcontext.Context, network, addr string) (mwnet.Conn, error) { return next(ctx, network, addr) }
}

func (mwHook) ProcessHook(next ProcessHook) ProcessHook {
	return func(ctx mwcontext.Context, cmd Cmder) error {
		if ctx == nil || ctx.Value(mwKey{}) != nil || !mwhook.Traced(ctx) {
			return next(ctx, cmd)
		}
		src, start := mwhook.Source(), mwtime.Now()
		err := next(mwcontext.WithValue(ctx, mwKey{}, true), cmd)
		key := ""
		if args := cmd.Args(); len(args) > 1 {
			key = mwfmt.Sprint(args[1])
		}
		hit := -1
		switch cmd.Name() {
		case "get", "mget", "hget", "hgetall", "hmget", "getex", "getdel", "exists", "smembers", "lrange", "zrange":
			hit = 1
			if err == Nil {
				hit = 0
			} else if err != nil {
				hit = -1
			}
		}
		mwhook.Cache(ctx, cmd.Name(), key, start, mwtime.Since(start), hit, src)
		return err
	}
}

func (mwHook) ProcessPipelineHook(next ProcessPipelineHook) ProcessPipelineHook {
	return func(ctx mwcontext.Context, cmds []Cmder) error {
		if ctx == nil || ctx.Value(mwKey{}) != nil || !mwhook.Traced(ctx) {
			return next(ctx, cmds)
		}
		src, start := mwhook.Source(), mwtime.Now()
		err := next(mwcontext.WithValue(ctx, mwKey{}, true), cmds)
		mwhook.Cache(ctx, "pipeline", "", start, mwtime.Since(start), -1, src)
		return err
	}
}
`,
	},
	{
		pkg: "google.golang.org/grpc",
		funcs: []fn{
			{name: "NewServer", params: []string{"...ServerOption"}, results: []string{"*Server"}},
		},
		file: `package grpc

import (
	mwcontext "context"
	mwdebug "runtime/debug"

	mwcodes "google.golang.org/grpc/codes"
	mwstatus "google.golang.org/grpc/status"
	` + hookImport + `
)

func NewServer(opt ...ServerOption) *Server {
	opts := append([]ServerOption{ChainUnaryInterceptor(mwUnary), ChainStreamInterceptor(mwStream)}, opt...)
	return mwOrig_NewServer(opts...)
}

func mwFailed(err error) bool {
	switch mwstatus.Code(err) {
	case mwcodes.Unknown, mwcodes.Internal, mwcodes.Unavailable, mwcodes.DataLoss, mwcodes.Unimplemented:
		return true
	}
	return false
}

func mwUnary(ctx mwcontext.Context, req any, info *UnaryServerInfo, handler UnaryHandler) (resp any, err error) {
	tctx, tok := mwhook.Start(ctx, "GRPC")
	if tok == nil {
		return handler(ctx, req)
	}
	done := false
	defer func() {
		var rec any
		if !done {
			if rec = recover(); rec != nil {
				mwhook.Panic(tctx, rec, mwdebug.Stack())
			}
		}
		mwhook.Finish(tok, "GRPC "+info.FullMethod, 0, 0, rec != nil || mwFailed(err))
		if rec != nil {
			// gRPC does not recover handler panics: the process is about to crash.
			mwhook.Flush()
			panic(rec)
		}
	}()
	resp, err = handler(tctx, req)
	done = true
	return resp, err
}

type mwStreamCtx struct {
	ServerStream
	ctx mwcontext.Context
}

func (s mwStreamCtx) Context() mwcontext.Context { return s.ctx }

func mwStream(srv any, ss ServerStream, info *StreamServerInfo, handler StreamHandler) (err error) {
	tctx, tok := mwhook.Start(ss.Context(), "GRPC")
	if tok == nil {
		return handler(srv, ss)
	}
	done := false
	defer func() {
		var rec any
		if !done {
			if rec = recover(); rec != nil {
				mwhook.Panic(tctx, rec, mwdebug.Stack())
			}
		}
		mwhook.Finish(tok, "GRPC "+info.FullMethod, 0, 0, rec != nil || mwFailed(err))
		if rec != nil {
			mwhook.Flush()
			panic(rec)
		}
	}()
	err = handler(srv, mwStreamCtx{ServerStream: ss, ctx: tctx})
	done = true
	return err
}
`,
	},
}
