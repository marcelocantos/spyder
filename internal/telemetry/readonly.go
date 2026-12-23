// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Read-only query limits. A caller may lower them, never raise them.
const (
	DefaultMaxRows = 500
	MaxRows        = 5000
	DefaultTimeout = 5 * time.Second
	MaxTimeout     = 30 * time.Second
	// maxCellBytes truncates one text cell, so a native battery dump per
	// row cannot turn a row cap into a multi-megabyte answer.
	maxCellBytes = 4096
)

// QueryResult is the answer to a read-only SELECT.
type QueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated,omitempty"` // more rows existed than MaxRows
	ElapsedMS int64    `json:"elapsed_ms"`
}

// ReadOnly runs one SELECT against the database on a separate read-only
// connection. It refuses anything but a single SELECT (or WITH ... SELECT
// or VALUES) statement, caps the rows returned and the time taken.
// maxRows and timeout of zero mean the defaults; larger than the ceilings
// mean the ceilings.
func (d *DB) ReadOnly(ctx context.Context, query string, maxRows int, timeout time.Duration) (*QueryResult, error) {
	if err := CheckSelect(query); err != nil {
		return nil, err
	}
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	maxRows = min(maxRows, MaxRows)
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	timeout = min(timeout, MaxTimeout)
	// The caller's own deadline may be sooner; the error then names the
	// limit that applied, not the one asked for.
	if dl, ok := ctx.Deadline(); ok {
		timeout = min(timeout, max(time.Until(dl), time.Millisecond))
	}

	ro, err := d.readOnlyHandle()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	rows, err := ro.QueryContext(ctx, query)
	if err != nil {
		return nil, queryErr(ctx, err, timeout)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	res := &QueryResult{Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) == maxRows {
			res.Truncated = true
			break
		}
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, c := range cells {
			cells[i] = cell(c)
		}
		res.Rows = append(res.Rows, cells)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(ctx, err, timeout)
	}
	res.RowCount = len(res.Rows)
	res.ElapsedMS = time.Since(start).Milliseconds()
	return res, nil
}

func queryErr(ctx context.Context, err error, timeout time.Duration) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("query exceeded %s", timeout)
	}
	return err
}

func cell(v any) any {
	switch x := v.(type) {
	case []byte:
		return truncateCell(string(x))
	case string:
		return truncateCell(x)
	default:
		return v
	}
}

func truncateCell(s string) string {
	if len(s) <= maxCellBytes {
		return s
	}
	return s[:maxCellBytes] + fmt.Sprintf("… [%d more bytes]", len(s)-maxCellBytes)
}

// readOnlyHandle opens the second connection pool. Three locks hold it
// read-only: the database file is opened mode=ro with query_only, an
// authorizer on every connection refuses all but reads (see
// authorizer.go), and CheckSelect refuses the text early with a clear
// error.
func (d *DB) readOnlyHandle() (*sql.DB, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ro != nil {
		return d.ro, nil
	}
	dsn := "file:" + d.path + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(2000)"
	ro, err := openReadOnly(dsn)
	if err != nil {
		return nil, fmt.Errorf("telemetry: open read-only: %w", err)
	}
	ro.SetMaxOpenConns(2)
	d.ro = ro
	return ro, nil
}

// CheckSelect accepts exactly one SELECT, WITH or VALUES statement. It
// reads the text the way SQLite does: string literals, quoted
// identifiers and comments hide their contents. ATTACH and DETACH are
// refused so a query cannot read another database file.
func CheckSelect(query string) error {
	words, err := sqlWords(query)
	if err != nil {
		return err
	}
	if len(words) == 0 {
		return errors.New("empty query")
	}
	switch words[0] {
	case "SELECT", "WITH", "VALUES":
	default:
		return fmt.Errorf("only a single SELECT statement is allowed, not %s", words[0])
	}
	for i, w := range words {
		switch w {
		case "ATTACH", "DETACH", "PRAGMA", "INSERT", "UPDATE", "DELETE", "DROP", "CREATE", "ALTER", "VACUUM", "REINDEX":
			return fmt.Errorf("%s is not allowed in a read-only query", w)
		case "REPLACE":
			// replace(x, y, z) is a string function; REPLACE INTO is a write.
			if i+1 < len(words) && words[i+1] == "INTO" {
				return fmt.Errorf("%s is not allowed in a read-only query", w)
			}
		}
	}
	return nil
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

// sqlWords returns the upper-cased bare words outside literals and
// comments, and fails if a statement separator is followed by more SQL.
func sqlWords(q string) ([]string, error) {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, strings.ToUpper(cur.String()))
			cur.Reset()
		}
	}
	semicolon := false
	for i := 0; i < len(q); i++ {
		c := q[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			flush()
			if semicolon {
				return nil, errors.New("only one statement is allowed")
			}
			j := strings.IndexByte(q[i+1:], c)
			for j >= 0 && i+1+j+1 < len(q) && q[i+1+j+1] == c { // doubled quote escapes itself
				k := strings.IndexByte(q[i+1+j+2:], c)
				if k < 0 {
					j = -1
					break
				}
				j += 2 + k
			}
			if j < 0 {
				return nil, errors.New("unterminated quoted text")
			}
			i += 1 + j
			words = append(words, "?")
		case c == '[':
			flush()
			if semicolon {
				return nil, errors.New("only one statement is allowed")
			}
			j := strings.IndexByte(q[i:], ']')
			if j < 0 {
				return nil, errors.New("unterminated [identifier]")
			}
			i += j
			words = append(words, "?")
		case c == '-' && i+1 < len(q) && q[i+1] == '-':
			flush()
			j := strings.IndexByte(q[i:], '\n')
			if j < 0 {
				i = len(q)
			} else {
				i += j
			}
		case c == '/' && i+1 < len(q) && q[i+1] == '*':
			flush()
			j := strings.Index(q[i+2:], "*/")
			if j < 0 {
				i = len(q)
			} else {
				i += 2 + j + 1
			}
		case c == ';':
			flush()
			semicolon = true
		case c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80:
			if semicolon {
				return nil, errors.New("only one statement is allowed")
			}
			cur.WriteByte(c)
		default:
			flush()
			// Anything but whitespace after the separator is a second
			// statement (or garbage SQLite will refuse); either way, no.
			if semicolon && !isSpace(c) {
				return nil, errors.New("only one statement is allowed")
			}
		}
	}
	flush()
	return words, nil
}
