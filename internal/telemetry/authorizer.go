// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"unsafe"

	"modernc.org/libc"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// The read-only pool is a hard boundary, not a text filter: every
// statement SQLite prepares on its connections passes through an
// authorizer that permits reading and nothing else. The text check in
// CheckSelect gives a readable error early; this is what holds when the
// text check is wrong or bypassed. modernc.org/sqlite exposes no
// authorizer API, so the connector reaches the connection handle the
// way the package's own hooks do and registers the callback itself. If
// a driver upgrade changes the connection's shape, opening a read-only
// connection fails, and ReadOnly fails with it: it never runs without
// the authorizer.

// authorizerAllows is the whole read-only policy. code is one of the
// SQLITE_* action codes; name is the function name for SQLITE_FUNCTION.
func authorizerAllows(code int32, name string) bool {
	switch code {
	case sqlite3.SQLITE_SELECT, // the statement is a SELECT
		sqlite3.SQLITE_READ,      // a column is read
		sqlite3.SQLITE_RECURSIVE: // a recursive CTE
		return true
	case sqlite3.SQLITE_FUNCTION:
		switch strings.ToLower(name) {
		case "load_extension", "fts3_tokenizer":
			return false
		}
		return true
	}
	// Everything else: ATTACH, DETACH, PRAGMA, every CREATE/DROP/ALTER,
	// INSERT/UPDATE/DELETE, transactions and savepoints, ANALYZE,
	// REINDEX, virtual-table creation.
	return false
}

// authorizerCallback is the sqlite3_set_authorizer trampoline.
func authorizerCallback(tls *libc.TLS, _ uintptr, code int32, z1, z2, z3, z4 uintptr) int32 {
	name := ""
	if code == sqlite3.SQLITE_FUNCTION && z2 != 0 {
		name = libc.GoString(z2)
	}
	if authorizerAllows(code, name) {
		return sqlite3.SQLITE_OK
	}
	return sqlite3.SQLITE_DENY
}

// cFuncPointer converts a top-level function to a C function pointer, as
// modernc.org/sqlite does for its own callbacks.
func cFuncPointer[T any](f T) uintptr {
	return *(*uintptr)(unsafe.Pointer(&struct{ f T }{f}))
}

// installAuthorizer registers authorizerCallback on a freshly opened
// modernc connection.
func installAuthorizer(c driver.Conn) error {
	v := reflect.ValueOf(c)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("unexpected connection type %T", c)
	}
	s := v.Elem()
	dbField, tlsField := s.FieldByName("db"), s.FieldByName("tls")
	if !dbField.IsValid() || dbField.Kind() != reflect.Uintptr ||
		!tlsField.IsValid() || tlsField.Type() != reflect.TypeOf((*libc.TLS)(nil)) {
		return fmt.Errorf("unexpected connection layout %T", c)
	}
	db := *(*uintptr)(unsafe.Pointer(dbField.UnsafeAddr()))
	tls := *(**libc.TLS)(unsafe.Pointer(tlsField.UnsafeAddr()))
	if db == 0 || tls == nil {
		return fmt.Errorf("connection %T is not open", c)
	}
	if rc := sqlite3.Xsqlite3_set_authorizer(tls, db, cFuncPointer(authorizerCallback), 0); rc != sqlite3.SQLITE_OK {
		return fmt.Errorf("sqlite3_set_authorizer: result code %d", rc)
	}
	return nil
}

// readOnlyConnector opens modernc connections and arms the authorizer on
// each before database/sql sees it.
type readOnlyConnector struct {
	drv driver.Driver
	dsn string
}

func (rc *readOnlyConnector) Connect(context.Context) (driver.Conn, error) {
	c, err := rc.drv.Open(rc.dsn)
	if err != nil {
		return nil, err
	}
	if err := installAuthorizer(c); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("telemetry: arm read-only authorizer: %w", err)
	}
	return c, nil
}

func (rc *readOnlyConnector) Driver() driver.Driver { return rc.drv }

// openReadOnly opens the read-only pool on dsn.
func openReadOnly(dsn string) (*sql.DB, error) {
	// sql.Open does not connect; it is the way to the registered driver.
	reg, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	drv := reg.Driver()
	_ = reg.Close()
	if _, ok := drv.(*sqlite.Driver); !ok {
		return nil, fmt.Errorf("telemetry: unexpected sqlite driver %T", drv)
	}
	return sql.OpenDB(&readOnlyConnector{drv: drv, dsn: dsn}), nil
}
