// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package battery

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeJSONL(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"ts":"2026-12-22T12:00:00Z","device_id":"A","battery_level":64}` + "\n" +
		`{"ts":"2026-12-22T12:01:00Z","device_id":"A","battery_level":63}` + "\n" +
		`{"ts":"2026-12-22T12:00:00Z","device_id":"B","battery_level":10}` + "\n" +
		`not json` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12-22.jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A second import of the same files, as after a crash between the
// commit and the rename of the directory, adds nothing.
func TestImportJSONLIsIdempotent(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dir := filepath.Join(t.TempDir(), "battery")
	writeJSONL(t, dir)
	for i, want := range []int{3, 0} {
		n, err := st.ImportJSONL(dir)
		if err != nil || n != want {
			t.Fatalf("import %d = %d, %v; want %d", i+1, n, err, want)
		}
		got, err := st.Query(Query{})
		if err != nil || len(got) != 3 {
			t.Fatalf("after import %d: %d samples, %v; want 3", i+1, len(got), err)
		}
	}
}

func TestAppendIgnoresASecondSampleForTheSameSecond(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ts := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	for range 2 {
		if err := st.Append(Sample{TS: ts, DeviceID: "A"}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := st.Query(Query{}); len(got) != 1 {
		t.Errorf("%d samples for one device and second; want 1", len(got))
	}
}
