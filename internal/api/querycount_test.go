package api

// A counting database/sql driver, so a guard test can assert how many
// statements an endpoint issues instead of timing it. Wall clock is not a
// usable guard here: the same scan measures 90 ms warm and seconds when the
// index pages are cold, but the statement count is the same everywhere.

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync"
	"testing"

	"github.com/andreisugu/stainich/internal/store"
)

// queryLog records every statement the store hands to the driver.
type queryLog struct {
	mu   sync.Mutex
	sqls []string
}

func (l *queryLog) record(query string) {
	l.mu.Lock()
	l.sqls = append(l.sqls, query)
	l.mu.Unlock()
}

func (l *queryLog) reset() {
	l.mu.Lock()
	l.sqls = nil
	l.mu.Unlock()
}

func (l *queryLog) statements() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.sqls...)
}

var (
	queryLogOnce sync.Once
	queryLogAll  = &queryLog{}
)

// installQueryCounter points the store at a wrapping driver that records every
// statement, and returns the log. It must run before the test opens its store.
func installQueryCounter(t *testing.T) *queryLog {
	t.Helper()
	queryLogOnce.Do(func() {
		probe, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			panic("query counter: open probe: " + err.Error())
		}
		inner := probe.Driver()
		probe.Close()
		sql.Register("sqlite-counted", countingDriver{inner: inner, log: queryLogAll})
	})
	previous := store.SQLiteDriver
	store.SQLiteDriver = "sqlite-counted"
	t.Cleanup(func() { store.SQLiteDriver = previous })
	queryLogAll.reset()
	return queryLogAll
}

// jobsScans counts the statements in the log that read the jobs table, which is
// the number the multi-queue endpoints must keep at one.
func (l *queryLog) jobsScans() int {
	n := 0
	for _, query := range l.statements() {
		if containsJobsFrom(query) {
			n++
		}
	}
	return n
}

func containsJobsFrom(query string) bool {
	for i := 0; i+len("FROM jobs") <= len(query); i++ {
		if query[i:i+len("FROM jobs")] == "FROM jobs" {
			return true
		}
	}
	return false
}

type countingDriver struct {
	inner driver.Driver
	log   *queryLog
}

func (d countingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	// The wrapper counts through the pre-context interfaces, so a driver that
	// moved to QueryerContext/ExecerContext would silently under-count.
	if _, ok := conn.(driver.Queryer); !ok {
		return nil, fmt.Errorf("query counter: conn does not implement driver.Queryer")
	}
	if _, ok := conn.(driver.Execer); !ok {
		return nil, fmt.Errorf("query counter: conn does not implement driver.Execer")
	}
	return countingConn{Conn: conn, log: d.log}, nil
}

// countingConn records one statement per call. modernc's driver implements only
// the pre-context interfaces, so database/sql reaches exactly one of
// Prepare/Query/Exec for each statement.
type countingConn struct {
	driver.Conn
	log *queryLog
}

func (c countingConn) Prepare(query string) (driver.Stmt, error) {
	c.log.record(query)
	return c.Conn.Prepare(query)
}

func (c countingConn) Query(query string, args []driver.Value) (driver.Rows, error) {
	c.log.record(query)
	return c.Conn.(driver.Queryer).Query(query, args)
}

func (c countingConn) Exec(query string, args []driver.Value) (driver.Result, error) {
	c.log.record(query)
	return c.Conn.(driver.Execer).Exec(query, args)
}
