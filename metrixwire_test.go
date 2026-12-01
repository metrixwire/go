package metrixwire

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// collector is a fake ingest endpoint.
type collector struct {
	mu     sync.Mutex
	traces []map[string]any
}

func (c *collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct{ Traces []map[string]any }
	json.NewDecoder(r.Body).Decode(&body)
	c.mu.Lock()
	c.traces = append(c.traces, body.Traces...)
	c.mu.Unlock()
}

func (c *collector) take() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.traces
	c.traces = nil
	return out
}

// enable points the SDK at a fresh collector for one test.
func enable(t *testing.T) *collector {
	t.Helper()
	c := &collector{}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	cfg := config{apiKey: "mw_test", endpoint: normalizeEndpoint(srv.URL), enabled: true}
	prev := sdk
	sdk.cfg, sdk.transport = cfg, newTransport(cfg)
	t.Cleanup(func() { sdk = prev })
	return c
}

func flushNow() { sdk.transport.flush(time.Second) }

func TestNormalizeEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"":                           defaultEndpoint,
		"http://localhost:3000":      "http://localhost:3000/ingest",
		"http://localhost:3000/":     "http://localhost:3000/ingest",
		"https://x.test/ingest":      "https://x.test/ingest",
		" https://x.test/ingest/ ":   "https://x.test/ingest",
		"https://x.test/base/ingest": "https://x.test/base/ingest",
	} {
		if got := normalizeEndpoint(in); got != want {
			t.Errorf("normalizeEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestServeRecordsRouteStatusAndBytes(t *testing.T) {
	c := enable(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		io.WriteString(w, "hello")
	})
	srv := httptest.NewServer(Wrap(Wrap(mux))) // wrapping twice must not double-trace
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/users/7")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	flushNow()
	got := c.take()
	if len(got) != 1 {
		t.Fatalf("want 1 trace, got %d", len(got))
	}
	tr := got[0]
	if tr["route"] != "GET /users/{id}" || tr["status"] != "success" || tr["method"] != "GET" {
		t.Errorf("unexpected trace %v", tr)
	}
	if meta, _ := tr["meta"].(map[string]any); meta["responseBytes"] != float64(5) {
		t.Errorf("responseBytes = %v", meta["responseBytes"])
	}
}

func TestDisabledIsPassThrough(t *testing.T) {
	prev := sdk
	sdk.cfg = config{}
	defer func() { sdk = prev }()
	called := false
	Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if ctxTrace(r.Context()) != nil {
			t.Error("no trace expected while disabled")
		}
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if !called {
		t.Fatal("handler not called")
	}
}

func TestEndpointDownNeverBlocks(t *testing.T) {
	cfg := config{apiKey: "k", endpoint: "http://127.0.0.1:1/ingest", enabled: true}
	tp := newTransport(cfg)
	for i := 0; i < queueSize*2; i++ { // overflow drops the oldest instead of blocking
		tp.enqueue(newTrace("GET"))
	}
	start := time.Now()
	tp.flush(500 * time.Millisecond)
	if time.Since(start) > 2*time.Second {
		t.Fatalf("flush ignored its limit: %v", time.Since(start))
	}
}

// ── database/sql ────────────────────────────────────────────────────────────

// fakeDriver implements only the mandatory interfaces, so the wrapper has to
// take every fallback path database/sql would take.
type fakeDriver struct{}
type fakeConn struct{}
type fakeStmt struct{ q string }
type fakeRows struct{ n, left int }
type fakeTx struct{}

func (fakeDriver) Open(string) (driver.Conn, error)            { return fakeConn{}, nil }
func (fakeConn) Prepare(q string) (driver.Stmt, error)         { return &fakeStmt{q: q}, nil }
func (fakeConn) Close() error                                  { return nil }
func (fakeConn) Begin() (driver.Tx, error)                     { return fakeTx{}, nil }
func (fakeTx) Commit() error                                   { return nil }
func (fakeTx) Rollback() error                                 { return nil }
func (s *fakeStmt) Close() error                               { return nil }
func (s *fakeStmt) NumInput() int                              { return -1 }
func (s *fakeStmt) Exec([]driver.Value) (driver.Result, error) { return driver.RowsAffected(1), nil }
func (s *fakeStmt) Query([]driver.Value) (driver.Rows, error) {
	return &fakeRows{left: 3}, nil
}
func (r *fakeRows) Columns() []string { return []string{"id"} }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.left == 0 {
		return io.EOF
	}
	r.left--
	dest[0] = int64(r.left)
	return nil
}

func init() { sql.Register("mwfake", fakeDriver{}) }

func TestSQLWrapperRecordsQueriesRowsAndTransactions(t *testing.T) {
	c := enable(t)
	db, err := Open("mwfake", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.QueryContext(r.Context(), "SELECT id FROM t")
		if err != nil {
			t.Error(err)
			return
		}
		n := 0
		for rows.Next() {
			var id int
			rows.Scan(&id)
			n++
		}
		rows.Close()
		if n != 3 {
			t.Errorf("rows = %d", n)
		}
		db.Exec("UPDATE t SET x = 1") // no context: the goroutine fallback applies
		tx, _ := db.BeginTx(r.Context(), nil)
		tx.ExecContext(r.Context(), "DELETE FROM t")
		tx.Commit()
		var cols []*sql.ColumnType
		if rs, err := db.QueryContext(r.Context(), "SELECT id FROM t"); err == nil {
			cols, _ = rs.ColumnTypes()
			rs.Close()
		}
		if len(cols) != 1 || cols[0].DatabaseTypeName() != "" {
			t.Errorf("column types = %v", cols)
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/db", nil))
	flushNow()
	got := c.take()
	if len(got) != 1 {
		t.Fatalf("want 1 trace, got %d", len(got))
	}
	var kinds []string
	for _, s := range got[0]["spans"].([]any) {
		sp := s.(map[string]any)
		kind := sp["type"].(string) + ":" + sp["description"].(string)
		if m, ok := sp["meta"].(map[string]any); ok && m["rowCount"] != nil {
			kind += ":" + strings.TrimSuffix(strings.TrimSuffix(jsonNum(m["rowCount"]), ".0"), "")
		}
		kinds = append(kinds, kind)
	}
	want := []string{
		"db_query:SELECT id FROM t:3",
		"db_query:UPDATE t SET x = 1",
		"db_query:DELETE FROM t",
		"custom:DB transaction",
		"db_query:SELECT id FROM t:0",
	}
	if strings.Join(kinds, "|") != strings.Join(want, "|") {
		t.Errorf("spans:\n got  %v\n want %v", kinds, want)
	}
}

func jsonNum(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestNoTraceOutsideRequests(t *testing.T) {
	c := enable(t)
	db, _ := Open("mwfake", "")
	defer db.Close()
	db.ExecContext(context.Background(), "SELECT 1")
	flushNow()
	if got := c.take(); len(got) != 0 {
		t.Fatalf("queries outside a request must not create traces: %v", got)
	}
}
