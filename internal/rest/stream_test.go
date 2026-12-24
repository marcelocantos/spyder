// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rest_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/adbserver"
	"github.com/marcelocantos/spyder/internal/device"
	"github.com/marcelocantos/spyder/internal/inventory"
	"github.com/marcelocantos/spyder/internal/logcapture"
	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/network"
	"github.com/marcelocantos/spyder/internal/rest"
	"github.com/marcelocantos/spyder/internal/testhome"
)

// stubStreamAdapter satisfies device.Adapter. LogStream sends a fixed
// set of lines then returns when ctx is done or lines are exhausted.
type stubStreamAdapter struct {
	lines []device.LogLine
}

func (s *stubStreamAdapter) List() ([]device.Info, error)                 { return nil, nil }
func (s *stubStreamAdapter) State(id string) (device.State, error)        { return device.State{}, nil }
func (s *stubStreamAdapter) Screenshot(id string) ([]byte, error)         { return nil, nil }
func (s *stubStreamAdapter) ListApps(id string) ([]device.AppInfo, error) { return nil, nil }
func (s *stubStreamAdapter) ResolveExecutable(id, b string) (string, bool, error) {
	return b, true, nil
}
func (s *stubStreamAdapter) LaunchApp(id, b string, env map[string]string) error {
	return nil
}
func (s *stubStreamAdapter) TerminateApp(id, b string) error  { return nil }
func (s *stubStreamAdapter) InstallApp(id, p string) error    { return nil }
func (s *stubStreamAdapter) UninstallApp(id, b string) error  { return nil }
func (s *stubStreamAdapter) AppPID(id, b string) (int, error) { return 0, nil }
func (s *stubStreamAdapter) Rotate(id, o string) error        { return nil }
func (s *stubStreamAdapter) Crashes(id string, _ time.Time, _ string) ([]device.CrashReport, error) {
	return nil, nil
}
func (s *stubStreamAdapter) StartRecording(id, dest string) (func() error, int, error) {
	return func() error { return nil }, 0, nil
}
func (s *stubStreamAdapter) StopRecording(id string, pid int) error                 { return nil }
func (s *stubStreamAdapter) ApplyNetwork(id string, p network.NetworkProfile) error { return nil }
func (s *stubStreamAdapter) ClearNetwork(id string) error                           { return nil }
func (s *stubStreamAdapter) LogRange(_ context.Context, id string, _ device.LogFilter, _, _ time.Time) ([]device.LogLine, error) {
	return s.lines, nil
}
func (s *stubStreamAdapter) LogStream(ctx context.Context, id string, _ device.LogFilter, out chan<- device.LogLine) error {
	for _, ll := range s.lines {
		select {
		case out <- ll:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

// newStreamTestServer wires up a handler with a stub iOS adapter that
// returns the given log lines.
func newStreamTestServer(t *testing.T, lines []device.LogLine) (string, func()) {
	t.Helper()
	stub := &stubStreamAdapter{lines: lines}
	h := spydermcp.NewHandlerWithAdapters(stub, nil)
	ts := httptest.NewServer(rest.NewHandler(h))
	return ts.URL, ts.Close
}

func TestLogStream_SSE_HappyPath(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	lines := []device.LogLine{
		{Timestamp: now, Process: "MyApp", Level: "info", Message: "hello"},
		{Timestamp: now.Add(time.Second), Process: "MyApp", Level: "error", Message: "world"},
	}
	base, teardown := newStreamTestServer(t, lines)
	defer teardown()

	body, _ := json.Marshal(map[string]any{"device": "00008103-001122334455667A"})
	resp, err := http.Post(base+rest.StreamPath, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q; want text/event-stream", ct)
	}

	var received []device.LogLine
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		var ll device.LogLine
		if err := json.Unmarshal([]byte(data), &ll); err != nil {
			t.Fatalf("unmarshal SSE event %q: %v", data, err)
		}
		received = append(received, ll)
	}

	if len(received) != 2 {
		t.Fatalf("received %d events; want 2", len(received))
	}
	if received[0].Message != "hello" {
		t.Errorf("event[0].Message = %q; want hello", received[0].Message)
	}
	if received[1].Message != "world" {
		t.Errorf("event[1].Message = %q; want world", received[1].Message)
	}
}

func TestLogStream_MissingDevice_Returns400(t *testing.T) {
	base, teardown := newStreamTestServer(t, nil)
	defer teardown()

	resp, err := http.Post(base+rest.StreamPath, "application/json",
		strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d; want 400", resp.StatusCode)
	}
}

func TestLogStream_WrongMethod_Returns405(t *testing.T) {
	base, teardown := newStreamTestServer(t, nil)
	defer teardown()

	resp, err := http.Get(base + rest.StreamPath)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d; want 405", resp.StatusCode)
	}
}

// Both user streams must deliver a line on a Wi-Fi-only phone. Exercise
// the real Android adapter, including selection and logcat parsing. The
// fake logcat stays open so a response buffered until EOF fails the test.
func TestWirelessLogStreams(t *testing.T) {
	dir := t.TempDir()
	testhome.Data(t, dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const inv = `[{"alias":"Phone","platform":"android","android_serial":"SERIAL"}]`
	const adb = `#!/bin/sh
case "$*" in
 'devices -l') echo '192.168.1.2:3333 device transport_id:7';;
 '-s SERIAL shell getprop ro.serialno'|'-t 7 shell getprop ro.serialno') echo SERIAL;;
 '-s SERIAL shell umask '*) cat > "$SPYDER_DATA_DIR/key";;
 *' shell { printf '*) set -- $4; { printf %s "$4" | tr -d ';'; cat "$SPYDER_DATA_DIR/key"; } | shasum -a 256;;
 '-t 7 logcat --format=threadtime'*)
   echo '04-15 14:23:01.123  1234  5678 I TestTag : over wifi'
   exec sleep 15;;
 *) exit 1;;
esac
`
	for file, data := range map[string]string{"inventory.json": inv, "adb": adb} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	usb := adbserver.ParseTransports("SERIAL device usb:1 transport_id:1")[0]
	if _, err := adbserver.EnrollUSB(t.Context(), "adb", inventory.New(), usb); err != nil {
		t.Fatal(err)
	}
	captures := logcapture.NewManager()
	defer captures.Close()
	h := spydermcp.NewHandler(spydermcp.WithLogCapture(captures))
	ts := httptest.NewServer(rest.NewHandler(h))
	defer ts.Close()
	for _, ref := range []string{"Phone", "192.168.1.2:3333"} {
		t.Run("follow "+ref, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+rest.StreamPath, strings.NewReader(`{"device":"`+ref+`"}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "data: ") || !strings.Contains(line, "over wifi") {
				t.Fatalf("SSE line %q: %v", line, err)
			}
		})
	}
	t.Run("capture", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		result, err := h.Dispatch(ctx, "log_capture_start", map[string]any{"device": "Phone"})
		cancel() // caller is gone, but the session must still run
		if err != nil || result.IsError {
			t.Fatalf("start: %+v %v", result, err)
		}
		sessions := captures.List()
		if len(sessions) != 1 {
			t.Fatalf("sessions %+v", sessions)
		}
		id := sessions[0].SessionID
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			got, err := captures.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Lines) > 0 && got.Lines[0].Message == "over wifi" {
				if _, err := captures.Stop(id); err != nil {
					t.Fatal(err)
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("capture never received a Wi-Fi log line")
	})
}
