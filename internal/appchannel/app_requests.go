// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package appchannel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

// App → spyder methods (🎯T345). The channel was always bidirectional on the
// wire; these are the first requests spyder services. A dev build asks what
// build spyder offers for its own package and pulls the bytes in chunks; it
// learns of a new publication from the build_offered push.
const (
	// MethodBuildOffer: params {} → the Build spyder publishes for this
	// session's package, or nil.
	MethodBuildOffer = "build_offer"
	// MethodBuildChunk: params {sha256, offset, length} → {data: bin}.
	MethodBuildChunk = "build_chunk"
	// PushBuildOffered (spyder → app): the session's publication changed;
	// params are the new offer (or nil when withdrawn).
	PushBuildOffered = "build_offered"
)

// RequestHandler services one request the app sent to spyder. It returns the
// result, or an error (an *RPCError keeps its code). It runs off the read
// loop, so a slow handler never stalls responses to spyder's own calls. ctx
// ends when the session does or appRequestTimeout passes.
type RequestHandler func(ctx context.Context, s *Session, method string, params msgpack.RawMessage) (any, error)

// maxAppRequests bounds a session's concurrent app → spyder requests. The
// engine's updater makes one call at a time; an app past this bound is
// misbehaving and loses its session, so it can neither make spyder hold many
// reply buffers nor stall the read loop on refusals it never reads.
const maxAppRequests = 2

// maxAppRequestsTotal bounds handlers running across every session, so the
// memory a handler may hold (a build chunk and its encodings) is bounded by
// this, not by the session count.
const maxAppRequestsTotal = 8

// appRequestTimeout bounds one handler.
const appRequestTimeout = 30 * time.Second

// SetRequestHandler installs the handler for app-initiated requests on every
// session accepted after this call. Without one, spyder answers
// method-not-found, as it always has.
func (m *Manager) SetRequestHandler(h RequestHandler) {
	m.mu.Lock()
	m.onRequest = h
	m.mu.Unlock()
}

func (m *Manager) requestHook() RequestHandler {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.onRequest
}

// servesAppRequests is the one rule for which sessions spyder services app
// requests on (dev builds among them): only a dial-in session, whose peer the
// dial-in port authorized from the network (tailnet identity, a lab device or
// loopback) before the hello. A launch listener's session (which may be on a
// LAN or 0.0.0.0 listener, with no peer authorization) gets method-not-found,
// as before 🎯T345.
func (s *Session) servesAppRequests() bool {
	return s.DialIn && IsDialInDevice(s.Peer) && s.onRequest != nil
}

// BundleID is the package this session is filed under: the key spyder
// launched it by, else the bundle id its hello named (dial-in).
func (s *Session) BundleID() string {
	if s.listener != nil && s.listener.Key.BundleID != "" {
		return s.listener.Key.BundleID
	}
	if h := s.HelloInfo(); h != nil {
		return h.BundleID
	}
	return ""
}

// handleAppRequest runs on the read loop. It never writes there: every reply,
// refusals included, is written by a goroutine holding one of the session's
// request slots, so an app that stops reading cannot stall the loop. An app
// with maxAppRequests already in flight is closed.
func (s *Session) handleAppRequest(env *Envelope) {
	select {
	case s.requestSlots <- struct{}{}:
	default:
		slog.Warn("appchannel: app exceeded its in-flight requests; closing", "session_id", s.ID,
			"peer", s.Peer, "method", truncate(env.Method, 64))
		// From the read loop itself: drop the connection as a peer
		// disconnect would (Close waits for this loop, so it cannot be
		// called here); the loop's next read ends the session.
		s.cancel()
		_ = s.conn.Close()
		return
	}
	go func() {
		defer func() { <-s.requestSlots }()
		result, err := s.serviceAppRequest(env)
		if err != nil {
			slog.Info("appchannel: app request failed", "session_id", s.ID, "method", truncate(env.Method, 64), "error", err)
		}
		s.replyAppRequest(env.ID, result, err)
	}()
}

func (s *Session) serviceAppRequest(env *Envelope) (any, error) {
	if !s.servesAppRequests() {
		return nil, &RPCError{Code: ErrCodeMethodNotFound, Message: fmt.Sprintf("spyder does not service %q", truncate(env.Method, 64))}
	}
	ctx, cancel := context.WithTimeout(context.Background(), appRequestTimeout)
	defer cancel()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-stop:
		}
	}()
	// Every session shares maxAppRequestsTotal; wait for one, but not past
	// the session or the request's deadline.
	slots := s.globalSlots
	if slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			return nil, &RPCError{Code: ErrCodeTimeout, Message: "spyder busy"}
		}
	}
	return s.onRequest(ctx, s, env.Method, env.Params)
}

func (s *Session) replyAppRequest(id uint64, result any, err error) {
	out := &Envelope{ID: id}
	if err == nil {
		raw, perr := PackParams(result)
		if perr == nil {
			out.Result = raw // nil result: a bare {id} response
		} else {
			err = perr
		}
	}
	if err != nil {
		var rpc *RPCError
		if !errors.As(err, &rpc) {
			rpc = &RPCError{Code: ErrCodeInternal, Message: err.Error()}
		}
		out.Error = rpc
	}
	_ = s.writeEnvelope(out)
}
