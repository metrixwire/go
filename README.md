# MetrixWire (Go)

Zero-config APM SDK for **Go 1.23+**. Build with `metrixwire-go` instead of
`go`, set your API key, and every HTTP request, database query, outbound HTTP
call, Redis command and panic is traced automatically. There is **no manual
span API** and no application code to change. Non-blocking: if the MetrixWire
endpoint is down, your app keeps running normally.

## Install

```bash
go install github.com/metrixwire/go/cmd/metrixwire-go@latest
```

## Usage — zero-config (recommended)

`metrixwire-go` is a drop-in for the `go` command. `build`, `install`, `run`
and `test` are instrumented; every other subcommand is passed straight through.

```bash
export METRIXWIRE_KEY=mw_your_key

metrixwire-go run .                # instead of: go run .
metrixwire-go build -o app ./cmd/server
```

That's it — no import, no middleware, no change to `go.mod`. Go programs are
compiled ahead of time, so the build step is where the instrumentation goes in:
it is the Go counterpart of Java's `-javaagent` or .NET's startup hook.

In a Dockerfile:

```dockerfile
RUN go install github.com/metrixwire/go/cmd/metrixwire-go@latest
RUN metrixwire-go build -o /app ./cmd/server
```

With goreleaser, set `gobinary: metrixwire-go` on the build.

## How it works

Nothing in your project is modified. For one build, `metrixwire-go`:

1. adds the SDK to the build with a temporary copy of `go.mod` (`-modfile`);
2. compiles small hooks into `net/http`, `database/sql` and the libraries
   below with an overlay (`-overlay`) — every server, router, ORM and client
   built on them is covered, whoever creates it;
3. runs the real `go` command with those two flags.

If anything about that fails, the program is built exactly as plain `go` would
build it, with a warning — `metrixwire-go` never breaks a build. A hook is only
compiled in when the function it wraps has exactly the signature it expects,
so a library release that changes an internal simply goes uninstrumented.

| What | Traced automatically | How |
|---|---|---|
| **net/http servers** (`http.ListenAndServe`, `http.Server`, `httptest`) | ✅ | Every request becomes a trace. Route from the `ServeMux` pattern (`GET /users/{id}`), status, response size. |
| **Gin · Echo · chi** | ✅ | They serve through net/http; the matched route (`/users/:id`, `/users/{id}`) is read from the router. Panics caught by their recover middleware are still recorded. |
| **Fiber** (fasthttp) | ✅ | Hooked in Fiber itself, since fasthttp bypasses net/http. |
| **gRPC servers** | ✅ | Unary and streaming calls (`GRPC /pkg.Service/Method`); `Internal`, `Unknown`, `Unavailable`, `DataLoss` and `Unimplemented` mark the trace as an error. |
| **database/sql** — `lib/pq`, pgx `stdlib`, MySQL, SQLite, SQL Server, … | ✅ | `sql.Open` funnels into `sql.OpenDB`, which is hooked — covers **GORM, sqlx, ent, bun, sqlc** and hand-written queries. `db_query` spans with SQL, timing and `rowCount`; transactions as `long_transaction` spans. |
| **pgx** (native `pgx.Conn` / `pgxpool`) | ✅ | Query tracer installed when you have not configured one; `BEGIN … COMMIT` becomes a transaction span. |
| **go-redis v9** | ✅ | Every client (`NewClient`, cluster, ring, failover) → `slow_cache_op` spans with hit/miss. |
| **Outbound HTTP** (`http.Get`, any `http.Client`, any transport) | ✅ | `http_call` spans with the URL (query string stripped) and `statusCode`. |
| **Panics** | ✅ | Recorded with the stack from the panic site, then re-raised — your program behaves exactly as before. |

Each trace also records a best-effort **memory delta** (`memoryMb`, heap bytes
allocated during the request) — the signals the MetrixWire detectors key on
(`n_plus_one_query`, `slow_db_query`, `large_result_set`, `long_transaction`,
`slow_endpoint`, `large_response_payload`, `memory_spike`,
`unhandled_exception`, …).

### Tying queries to requests

A query lands on the request that ran it when it gets the request's context
(`db.QueryContext(r.Context(), …)`, `gorm.WithContext`, `c.Request.Context()`,
Fiber's `c.Context()`). Queries without one (`db.Query(…)`) are tied to the
request served by the same goroutine. A goroutine your handler starts itself
only carries the trace if you pass it the request's context.

## Usage — explicit (when the build cannot use metrixwire-go)

For Bazel or another custom toolchain, import the package and wrap the server
and the database. This boots the same automatic instrumentation; it is **not**
a manual span API:

```go
import "github.com/metrixwire/go"

db, err := metrixwire.Open("postgres", dsn)        // instead of sql.Open
http.ListenAndServe(":8080", metrixwire.Wrap(mux)) // any http.Handler, incl. Gin/Echo/chi
```

Outbound calls through `http.DefaultTransport` are covered too. Framework route
names, Fiber, gRPC, native pgx and go-redis need the `metrixwire-go` build.
Using both is harmless: nothing is recorded twice.

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `METRIXWIRE_KEY` | *(none)* | Your project API key. **Required** — without it the SDK stays disabled (with a warning). |
| `METRIXWIRE_ENDPOINT` | `https://metrixwire.com/ingest` | Ingest URL. A base URL is fine — `/ingest` is appended if missing. Only needed for a self-hosted instance — the default is MetrixWire. |
| `METRIXWIRE_ENABLED` | `true` | Master switch. Set to `false` to disable entirely. |
| `METRIXWIRE_ENVIRONMENT` | *(none)* | Free-form label for where the app runs (`production`, `staging`, a client's name…). Data and issues are then kept per environment. |
| `METRIXWIRE_VISITOR` | `on` | Set to `off` to stop forwarding visitor details (device, language, location headers). The IP address is never stored. |
| `METRIXWIRE_INSTRUMENT` | *(on)* | `off` makes `metrixwire-go` run plain `go`. |
| `METRIXWIRE_GO_DEBUG` | *(unset)* | Set to `1` to print which packages were instrumented. |

## Non-blocking behavior

- Traces are batched and sent from a background goroutine (every ~5s, or as
  soon as ~20 are queued) with a 3s timeout.
- The queue is bounded and drops the oldest under pressure — monitoring never
  back-pressures your app.
- **All** transport and instrumentation errors are swallowed.
- Queued traces are flushed (for at most 3s) before `os.Exit`/`log.Fatal`, and
  before a panic that net/http does not recover (Fiber, gRPC) ends the process.

## Limitations

- `metrixwire-go` needs module mode. With `vendor/`, run
  `go get github.com/metrixwire/go && go mod vendor` once.
- Code that unwraps the database/sql driver connection (`sql.Conn.Raw`, pgx's
  `stdlib.AcquireConn`) receives the SDK's wrapper. Use a native `pgxpool` for
  that instead.
- The SDK's version follows every other MetrixWire SDK. Go puts major versions
  2+ in the module path, so a 2.x release will be `github.com/metrixwire/go/v2`.

## Development

```bash
cd sdks/go
go test -race ./...

# Build a demo against this checkout instead of the published module:
go build -o /tmp/metrixwire-go ./cmd/metrixwire-go
METRIXWIRE_GO_SDK=$PWD /tmp/metrixwire-go run ../../apps/demos/go/native
```

The SDK has **no** dependencies outside the standard library.
