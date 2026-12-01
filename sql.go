package metrixwire

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"time"
)

// Open is a drop-in for sql.Open with query tracing. Only needed when the
// build does not go through metrixwire-go, which hooks sql.Open/sql.OpenDB
// itself (covering GORM, sqlx, ent, bun, sqlc, …).
func Open(driverName, dataSourceName string) (*sql.DB, error) {
	db, err := sql.Open(driverName, dataSourceName)
	if err != nil || hooked.sql {
		return db, err
	}
	d := db.Driver()
	db.Close()
	var c driver.Connector
	if dc, ok := d.(driver.DriverContext); ok {
		if c, err = dc.OpenConnector(dataSourceName); err != nil {
			return nil, err
		}
	} else {
		c = dsnConnector{dsn: dataSourceName, driver: d}
	}
	return sql.OpenDB(wrapConnector(c)), nil
}

// OpenDB is a drop-in for sql.OpenDB with query tracing (see Open).
func OpenDB(c driver.Connector) *sql.DB {
	if hooked.sql {
		return sql.OpenDB(c)
	}
	return sql.OpenDB(wrapConnector(c))
}

type dsnConnector struct {
	dsn    string
	driver driver.Driver
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.driver.Open(c.dsn) }
func (c dsnConnector) Driver() driver.Driver                        { return c.driver }

// inSQLKey marks a context as already traced by the database/sql layer, so a
// driver that is itself instrumented (pgx's stdlib on top of pgx) is not
// counted twice.
type inSQLKey struct{}

func markSQL(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, inSQLKey{}, true)
}

// wrapConnector is installed into sql.OpenDB by metrixwire-go.
func wrapConnector(c driver.Connector) driver.Connector {
	if c == nil {
		return c
	}
	if _, ok := c.(*connector); ok {
		return c
	}
	return &connector{inner: c}
}

type connector struct{ inner driver.Connector }

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &conn_{inner: conn}, nil
}

func (c *connector) Driver() driver.Driver { return c.inner.Driver() }

func (c *connector) Close() error {
	if cl, ok := c.inner.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

func recordQuery(t *trace, query string, start time.Time, d time.Duration, src string, rows int64) {
	if t == nil || query == "" {
		return
	}
	var meta map[string]any
	if rows >= 0 {
		meta = map[string]any{"rowCount": rows}
	}
	t.addSpan(span{typ: "db_query", desc: query, start: start, duration: d, source: src, meta: meta})
}

func recordTx(t *trace, start time.Time, src string) {
	if t == nil {
		return
	}
	t.addSpan(span{typ: "custom", desc: "DB transaction", start: start, duration: time.Since(start), source: src,
		meta: map[string]any{"kind": "transaction"}})
}

// skipErr reports errors that mean "this attempt did not run", which
// database/sql retries another way; they must not produce a span.
func skipErr(err error) bool {
	return errors.Is(err, driver.ErrSkip) || errors.Is(err, driver.ErrBadConn)
}

// conn_ wraps a driver.Conn. It implements every optional interface and falls
// back exactly the way database/sql does when the wrapped conn lacks one.
type conn_ struct{ inner driver.Conn }

func (c *conn_) Prepare(query string) (driver.Stmt, error) {
	st, err := c.inner.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &stmt{inner: st, conn: c.inner, query: query}, nil
}

func (c *conn_) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if pc, ok := c.inner.(driver.ConnPrepareContext); ok {
		st, err = pc.PrepareContext(markSQL(ctx), query)
	} else {
		st, err = c.inner.Prepare(query)
		if err == nil {
			select {
			case <-ctx.Done():
				st.Close()
				return nil, ctx.Err()
			default:
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return &stmt{inner: st, conn: c.inner, query: query}, nil
}

func (c *conn_) Close() error { return c.inner.Close() }

//nolint:staticcheck // database/sql still calls Begin on drivers without BeginTx.
func (c *conn_) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *conn_) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	t := traceFrom(ctx)
	src := ""
	if t != nil {
		src = sourceLocation()
	}
	start := time.Now()
	var tx driver.Tx
	var err error
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		tx, err = bt.BeginTx(markSQL(ctx), opts)
	} else {
		if opts.Isolation != driver.IsolationLevel(sql.LevelDefault) {
			return nil, errors.New("sql: driver does not support non-default isolation level")
		}
		if opts.ReadOnly {
			return nil, errors.New("sql: driver does not support read-only transactions")
		}
		tx, err = c.inner.Begin() //nolint:staticcheck
	}
	if err != nil {
		return nil, err
	}
	return &tx_{inner: tx, trace: t, start: start, src: src}, nil
}

func (c *conn_) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	var res driver.Result
	var err error
	t := traceFrom(ctx)
	src := ""
	if t != nil {
		src = sourceLocation()
	}
	start := time.Now()
	if ec, ok := c.inner.(driver.ExecerContext); ok {
		res, err = ec.ExecContext(markSQL(ctx), query, args)
	} else if e, ok := c.inner.(driver.Execer); ok { //nolint:staticcheck
		var vals []driver.Value
		if vals, err = namedToValues(args); err != nil {
			return nil, err
		}
		res, err = e.Exec(query, vals)
	} else {
		return nil, driver.ErrSkip
	}
	if !skipErr(err) {
		recordQuery(t, query, start, time.Since(start), src, -1)
	}
	return res, err
}

func (c *conn_) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	var rows driver.Rows
	var err error
	t := traceFrom(ctx)
	src := ""
	if t != nil {
		src = sourceLocation()
	}
	start := time.Now()
	if qc, ok := c.inner.(driver.QueryerContext); ok {
		rows, err = qc.QueryContext(markSQL(ctx), query, args)
	} else if q, ok := c.inner.(driver.Queryer); ok { //nolint:staticcheck
		var vals []driver.Value
		if vals, err = namedToValues(args); err != nil {
			return nil, err
		}
		rows, err = q.Query(query, vals)
	} else {
		return nil, driver.ErrSkip
	}
	if skipErr(err) {
		return rows, err
	}
	if err != nil {
		recordQuery(t, query, start, time.Since(start), src, -1)
		return nil, err
	}
	return newRows(rows, t, query, start, src), nil
}

func (c *conn_) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *conn_) ResetSession(ctx context.Context) error {
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *conn_) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *conn_) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := c.inner.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

// Raw access (sql.Conn.Raw) keeps working for code that type-asserts the
// driver's own connection type.
func (c *conn_) Unwrap() driver.Conn { return c.inner }

type tx_ struct {
	inner driver.Tx
	trace *trace
	start time.Time
	src   string
}

func (t *tx_) Commit() error {
	err := t.inner.Commit()
	recordTx(t.trace, t.start, t.src)
	return err
}

func (t *tx_) Rollback() error {
	err := t.inner.Rollback()
	recordTx(t.trace, t.start, t.src)
	return err
}

type stmt struct {
	inner driver.Stmt
	conn  driver.Conn
	query string
}

func (s *stmt) Close() error  { return s.inner.Close() }
func (s *stmt) NumInput() int { return s.inner.NumInput() }

//nolint:staticcheck
func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamed(args))
}

//nolint:staticcheck
func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamed(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	t := traceFrom(ctx)
	src := ""
	if t != nil {
		src = sourceLocation()
	}
	start := time.Now()
	var res driver.Result
	var err error
	if ec, ok := s.inner.(driver.StmtExecContext); ok {
		res, err = ec.ExecContext(markSQL(ctx), args)
	} else {
		var vals []driver.Value
		if vals, err = namedToValues(args); err != nil {
			return nil, err
		}
		res, err = s.inner.Exec(vals) //nolint:staticcheck
	}
	if !skipErr(err) {
		recordQuery(t, s.query, start, time.Since(start), src, -1)
	}
	return res, err
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	t := traceFrom(ctx)
	src := ""
	if t != nil {
		src = sourceLocation()
	}
	start := time.Now()
	var rows driver.Rows
	var err error
	if qc, ok := s.inner.(driver.StmtQueryContext); ok {
		rows, err = qc.QueryContext(markSQL(ctx), args)
	} else {
		var vals []driver.Value
		if vals, err = namedToValues(args); err != nil {
			return nil, err
		}
		rows, err = s.inner.Query(vals) //nolint:staticcheck
	}
	if skipErr(err) {
		return rows, err
	}
	if err != nil {
		recordQuery(t, s.query, start, time.Since(start), src, -1)
		return nil, err
	}
	return newRows(rows, t, s.query, start, src), nil
}

// CheckNamedValue mirrors database/sql: the statement's checker wins, then the
// connection's, then the default conversion.
func (s *stmt) CheckNamedValue(nv *driver.NamedValue) error {
	if ch, ok := s.inner.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	if ch, ok := s.conn.(driver.NamedValueChecker); ok {
		return ch.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

// rows counts the rows read and records the query span once they are drained
// or closed. The duration is the execution time, not the caller's loop.
type rows struct {
	inner    driver.Rows
	trace    *trace
	query    string
	start    time.Time
	duration time.Duration
	src      string
	count    int64
	recorded bool
}

func newRows(r driver.Rows, t *trace, query string, start time.Time, src string) driver.Rows {
	return &rows{inner: r, trace: t, query: query, start: start, duration: time.Since(start), src: src}
}

func (r *rows) record() {
	if !r.recorded {
		r.recorded = true
		recordQuery(r.trace, r.query, r.start, r.duration, r.src, r.count)
	}
}

func (r *rows) Columns() []string { return r.inner.Columns() }

func (r *rows) Close() error {
	r.record()
	return r.inner.Close()
}

func (r *rows) Next(dest []driver.Value) error {
	err := r.inner.Next(dest)
	if err == nil {
		r.count++
	}
	return err
}

func (r *rows) HasNextResultSet() bool {
	if n, ok := r.inner.(driver.RowsNextResultSet); ok {
		return n.HasNextResultSet()
	}
	return false
}

func (r *rows) NextResultSet() error {
	if n, ok := r.inner.(driver.RowsNextResultSet); ok {
		return n.NextResultSet()
	}
	return io.EOF
}

// The column-type methods return what database/sql uses when a driver does
// not implement them.

func (r *rows) ColumnTypeScanType(i int) reflect.Type {
	if c, ok := r.inner.(driver.RowsColumnTypeScanType); ok {
		return c.ColumnTypeScanType(i)
	}
	return reflect.TypeOf(new(any)).Elem()
}

func (r *rows) ColumnTypeDatabaseTypeName(i int) string {
	if c, ok := r.inner.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return c.ColumnTypeDatabaseTypeName(i)
	}
	return ""
}

func (r *rows) ColumnTypeLength(i int) (int64, bool) {
	if c, ok := r.inner.(driver.RowsColumnTypeLength); ok {
		return c.ColumnTypeLength(i)
	}
	return 0, false
}

func (r *rows) ColumnTypeNullable(i int) (bool, bool) {
	if c, ok := r.inner.(driver.RowsColumnTypeNullable); ok {
		return c.ColumnTypeNullable(i)
	}
	return false, false
}

func (r *rows) ColumnTypePrecisionScale(i int) (int64, int64, bool) {
	if c, ok := r.inner.(driver.RowsColumnTypePrecisionScale); ok {
		return c.ColumnTypePrecisionScale(i)
	}
	return 0, 0, false
}

func namedToValues(named []driver.NamedValue) ([]driver.Value, error) {
	out := make([]driver.Value, len(named))
	for i, nv := range named {
		if nv.Name != "" {
			return nil, errors.New("sql: driver does not support the use of Named Parameters")
		}
		out[i] = nv.Value
	}
	return out, nil
}

func valuesToNamed(vals []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(vals))
	for i, v := range vals {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}
