// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/logcatbuf"
)

// Large logcat buffers on lab Android devices (🎯T284). Every
// logcatBufferInterval the daemon reads each USB-attached Android device's
// boot id and, on a boot it has not seen, grows the logcat buffers. The
// result shows as logcat_buffer on devices rows and device_state.

// logcatBufferInterval is how often devices are checked for a new boot.
const logcatBufferInterval = time.Minute

// logcatBufferTimeout bounds one device's check.
const logcatBufferTimeout = 20 * time.Second

// logcatBufferAttr is the inventory attribute that overrides the size for
// one device: "off" leaves its buffers alone, a size such as "32M" asks
// for that instead of logcatbuf.DefaultBytes.
const logcatBufferAttr = "logcat_buffer"

// logcatBufferOff is the logcatBufferAttr value that opts a device out.
const logcatBufferOff = "off"

// logcatBuffers holds each device's status on its current boot.
type logcatBuffers struct {
	mu  sync.Mutex
	adb logcatbuf.Adb
	by  map[string]logcatbuf.Status
}

// StartLogcatBuffers applies large logcat buffers to Android devices as
// they attach and after they reboot, until ctx ends.
func (h *Handler) StartLogcatBuffers(ctx context.Context) {
	if h == nil {
		return
	}
	l := h.setLogcatBuffers(runAdbLAN)
	slog.Info("logcat: buffer sizing started", "want", logcatbuf.SizeArg(logcatbuf.DefaultBytes), "interval", logcatBufferInterval)
	t := time.NewTicker(logcatBufferInterval)
	defer t.Stop()
	for {
		h.applyLogcatBuffers(ctx, l)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SetLogcatBufferAdbForTest installs the adb runner without the loop and
// returns a function that runs one pass.
func (h *Handler) SetLogcatBufferAdbForTest(adb logcatbuf.Adb) func(context.Context) {
	l := h.setLogcatBuffers(adb)
	return func(ctx context.Context) { h.applyLogcatBuffers(ctx, l) }
}

func (h *Handler) setLogcatBuffers(adb logcatbuf.Adb) *logcatBuffers {
	l := &logcatBuffers{adb: adb, by: map[string]logcatbuf.Status{}}
	h.lanMu.Lock()
	h.logcat = l
	h.lanMu.Unlock()
	return l
}

func (h *Handler) logcatBuffers() *logcatBuffers {
	h.lanMu.Lock()
	defer h.lanMu.Unlock()
	return h.logcat
}

// logcatWant returns the size to ask for on device id, or 0 when its
// inventory entry opts it out.
func (h *Handler) logcatWant(id string) int64 {
	e, ok := h.inventory.Lookup(id)
	if !ok {
		return logcatbuf.DefaultBytes
	}
	v := strings.TrimSpace(e.Attrs[logcatBufferAttr])
	switch {
	case v == "":
		return logcatbuf.DefaultBytes
	case strings.EqualFold(v, logcatBufferOff):
		return 0
	}
	n, err := logcatbuf.ParseSize(v)
	if err != nil {
		slog.Warn("logcat: ignoring a bad inventory size", "device", id, "attr", logcatBufferAttr, "value", v, "error", err)
		return logcatbuf.DefaultBytes
	}
	return n
}

// applyLogcatBuffers checks every target once.
func (h *Handler) applyLogcatBuffers(ctx context.Context, l *logcatBuffers) {
	for _, d := range h.lanTargets("") {
		want := h.logcatWant(d.UUID)
		if want == 0 {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, logcatBufferTimeout)
		boot, err := logcatbuf.BootID(dctx, l.adb, d.UUID)
		if err != nil {
			cancel()
			slog.Debug("logcat: boot id unreadable", "device", d.UUID, "error", err)
			continue
		}
		l.mu.Lock()
		prev, seen := l.by[d.UUID]
		l.mu.Unlock()
		if seen && prev.BootID == boot && prev.WantBytes == want && prev.Error == "" {
			cancel()
			continue
		}
		st := logcatbuf.Apply(dctx, l.adb, d.UUID, boot, want, time.Now())
		cancel()
		l.mu.Lock()
		l.by[d.UUID] = st
		l.mu.Unlock()
		if st.Error != "" {
			slog.Warn("logcat: could not size the buffer", "device", d.UUID, "error", st.Error)
		} else if st.Changed {
			slog.Info("logcat: buffer grown", "device", d.UUID, "size_bytes", st.SizeBytes,
				"want_bytes", st.WantBytes, "persisted", st.Persisted, "note", st.Note)
		}
	}
}

// logcatStatusFor returns device id's buffer status on its current boot,
// or nil.
func (h *Handler) logcatStatusFor(id string) *logcatbuf.Status {
	l := h.logcatBuffers()
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.by[id]
	if !ok {
		return nil
	}
	return &st
}
