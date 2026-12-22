// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A length prefix alone must not allocate the frame it announces.
func TestReadFrameGrowsWithBytesNotPrefix(t *testing.T) {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], MaxFrameBytes)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range 20 {
		if _, err := ReadFrame(bytes.NewReader(append(hdr[:], 1, 2, 3))); err == nil {
			t.Fatal("short frame decoded")
		}
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8*frameReadChunk*20 {
		t.Fatalf("20 stalled 16 MiB prefixes allocated %d bytes", grew)
	}
}

func TestReadFrameLimit(t *testing.T) {
	var buf bytes.Buffer
	raw, _ := PackParams(Hello{AppName: strings.Repeat("x", 4096)})
	_ = WriteFrame(&buf, &Envelope{ID: 1, Method: MethodHello, Params: raw})
	if _, err := ReadFrameLimit(bytes.NewReader(buf.Bytes()), 1024); err == nil {
		t.Fatal("frame over the limit accepted")
	}
	if _, err := ReadFrameLimit(bytes.NewReader(buf.Bytes()), 1<<20); err != nil {
		t.Fatal(err)
	}
}

// A duplicate response id must not wedge the read loop.
func TestDuplicateResponseDoesNotBlockReadLoop(t *testing.T) {
	m, l := startManagerAndListener(t)
	_ = m
	app := newFakeApp(t, "127.0.0.1:"+itoa(l.Port), []string{"echo"})
	defer app.close()
	app.on("echo", func([]byte) (any, error) { return "ok", nil })
	s := waitSession(t, l)
	// Answer the next request twice by hand: register the handler to
	// write an extra copy of its own response.
	app.on("dup", func([]byte) (any, error) { return nil, nil })
	done := make(chan error, 1)
	go func() {
		p := &pending{id: 99, done: make(chan *Envelope, 1)}
		s.mu.Lock()
		s.pending[99] = p
		s.mu.Unlock()
		raw, _ := PackParams("a")
		for range 3 {
			app.writeFrame(&Envelope{ID: 99, Result: raw})
		}
		<-p.done
		s.mu.Lock()
		delete(s.pending, 99)
		s.mu.Unlock()
		_, err := s.Call(context.Background(), "echo", nil, time.Second)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("call after duplicate responses: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read loop wedged by a duplicate response")
	}
}

// Progress pushes reset the idle budget but never extend a Call past
// MaxCallDuration.
func TestCallHasAnAbsoluteBound(t *testing.T) {
	old := MaxCallDuration
	MaxCallDuration = 400 * time.Millisecond
	t.Cleanup(func() { MaxCallDuration = old })
	_, l := startManagerAndListener(t)
	app := newFakeApp(t, "127.0.0.1:"+itoa(l.Port), []string{"slow"})
	defer app.close()
	app.on("slow", func([]byte) (any, error) { time.Sleep(time.Hour); return nil, nil })
	s := waitSession(t, l)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				_ = app.push(PushProgress, ProgressPush{MainQueue: 1})
			}
		}
	}()
	start := time.Now()
	_, err := s.Call(context.Background(), "slow", nil, 200*time.Millisecond)
	if err == nil {
		t.Fatal("call returned without a response")
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("call held %s by progress pushes", el)
	}
}

// Log pushes are bounded by bytes as well as lines.
func TestLogBufferBoundedByBytes(t *testing.T) {
	_, l := startManagerAndListener(t)
	app := newFakeApp(t, "127.0.0.1:"+itoa(l.Port), nil)
	defer app.close()
	s := waitSession(t, l)
	big := strings.Repeat("y", 1<<20)
	for range 48 {
		if err := app.push(PushLog, LogPush{Level: "info", Format: big}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		dropped, bytes := s.logDropped, s.logBytes
		s.mu.Unlock()
		if dropped >= 48-DefaultLogBufferBytes/(1<<20) {
			if bytes > DefaultLogBufferBytes {
				t.Fatalf("log buffer holds %d bytes", bytes)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("log pushes not dropped at the byte cap")
}

func waitSession(t *testing.T, l *Listener) *Session {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ss := l.Sessions(); len(ss) > 0 {
			return ss[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no session")
	return nil
}
