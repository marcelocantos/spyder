// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The read-only pool is a hard boundary: with the text check bypassed
// (the handle is used directly), nothing but reading gets through.
func TestReadOnlyHandleAuthorizerRefusesEverythingButReads(t *testing.T) {
	db := openTest(t)
	ro, err := db.readOnlyHandle()
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other.db")
	for _, q := range []string{
		`PRAGMA query_only=0`,
		`PRAGMA user_version=7`,
		`CREATE TEMP TABLE t(x)`,
		`CREATE TABLE main.t(x)`,
		`CREATE VIEW v AS SELECT 1`,
		`ATTACH ':memory:' AS m`,
		`ATTACH '` + other + `' AS o`,
		`DETACH main`,
		`INSERT INTO devices VALUES ('x','','',0,0)`,
		`UPDATE devices SET alias='x'`,
		`DELETE FROM devices`,
		`DROP TABLE samples`,
		`BEGIN`,
		`SAVEPOINT s`,
		`ANALYZE`,
		`REINDEX`,
		`SELECT 1; CREATE TEMP TABLE t(x)`,
		`SELECT load_extension('x')`,
	} {
		_, err := ro.ExecContext(context.Background(), q)
		if err == nil {
			t.Errorf("read-only handle ran %q", q)
		}
	}
	if _, err := os.Stat(other); err == nil {
		t.Errorf("ATTACH created %s", other)
	}
	// query_only is still on after the refused PRAGMA.
	var qo int
	if err := ro.QueryRow(`SELECT query_only FROM pragma_query_only`).Scan(&qo); err == nil && qo != 1 {
		t.Errorf("query_only = %d", qo)
	}
}

func TestReadOnlyHandleAuthorizerStillReads(t *testing.T) {
	db := openTest(t)
	_ = db.AddEvent(ev(0, KindConnected, TransportNone, TransportUSB), "S24", "android")
	ro, err := db.readOnlyHandle()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT * FROM event_log`,
		`SELECT count(*), max(ts), replace(kind,'c','k'), datetime(ts,'unixepoch'), json_extract('{"a":1}','$.a') FROM link_events`,
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<5) SELECT sum(x) FROM c`,
		`SELECT name FROM sqlite_master`,
		`SELECT e.kind, d.alias FROM link_events e JOIN devices d USING (device_id) ORDER BY e.ts`,
		`VALUES (1),(2)`,
	} {
		rows, err := ro.QueryContext(context.Background(), q)
		if err != nil {
			t.Errorf("refused %q: %v", q, err)
			continue
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			t.Errorf("reading %q: %v", q, err)
		}
		_ = rows.Close()
	}
}

func TestAuthorizerPolicy(t *testing.T) {
	for _, code := range []int32{21, 20, 33} { // SELECT, READ, RECURSIVE
		if !authorizerAllows(code, "") {
			t.Errorf("code %d refused", code)
		}
	}
	if !authorizerAllows(31, "COUNT") || authorizerAllows(31, "Load_Extension") {
		t.Error("function policy wrong")
	}
	for _, code := range []int32{0, 1, 2, 3, 4, 9, 11, 18, 19, 22, 24, 25, 26, 27, 28, 29, 30, 32, 34} {
		if authorizerAllows(code, "") {
			t.Errorf("code %d allowed", code)
		}
	}
}

func TestCheckSelectRefusesAnySecondStatement(t *testing.T) {
	for _, q := range []string{
		`SELECT 1; [x]`,
		`SELECT 1; (SELECT 2)`,
		`SELECT 1; 2`,
		`SELECT 1; *`,
		`SELECT 1; 'x'`,
		`SELECT 1; "x"`,
		`SELECT 1; ` + "`x`",
		`SELECT 1; SELECT 2`,
		`SELECT 1; /* c */ DELETE FROM samples`,
		`REPLACE INTO devices VALUES ('x','','',0,0)`,
		`SELECT 1 WHERE 1 = (SELECT 1); REPLACE INTO devices VALUES ('x','','',0,0)`,
	} {
		if err := CheckSelect(q); err == nil {
			t.Errorf("accepted %q", q)
		}
	}
	for _, q := range []string{
		`SELECT 1;`,
		`SELECT 1; `,
		"SELECT 1;\n-- trailing comment\n",
		`SELECT 1; /* only a comment */`,
		`SELECT replace(detail, 'a', 'b') FROM link_events`,
		`SELECT REPLACE (detail, 'a', 'b') FROM link_events`,
	} {
		if err := CheckSelect(q); err != nil {
			t.Errorf("refused %q: %v", q, err)
		}
	}
	if !strings.Contains(CheckSelect(`SELECT 1; [x]`).Error(), "one statement") {
		t.Error("unhelpful message")
	}
}
