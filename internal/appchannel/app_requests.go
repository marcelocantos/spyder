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
// loop, so a slow handler never stalls responses to spyder's own calls.
type RequestHandler func(ctx context.Context, s *Session, method string, params msgpack.RawMessage) (any, error)

// maxAppRequests bounds a session's concurrent app → spyder requests, so a
// misbehaving app cannot make spyder hold many chunk buffers at once.
const maxAppRequests = 4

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

func (s *Session) handleAppRequest(env *Envelope) {
	reply := func(result any, err error) {
		out := &Envelope{ID: env.ID}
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
	h := s.onRequest
	if h == nil {
		reply(nil, &RPCError{Code: ErrCodeMethodNotFound, Message: fmt.Sprintf("spyder does not service %q", env.Method)})
		return
	}
	select {
	case s.requestSlots <- struct{}{}:
	default:
		reply(nil, &RPCError{Code: ErrCodeInvalidRequest, Message: "too many requests in flight"})
		return
	}
	go func() {
		defer func() { <-s.requestSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), appRequestTimeout)
		defer cancel()
		result, err := h(ctx, s, env.Method, env.Params)
		if err != nil {
			slog.Info("appchannel: app request failed", "session_id", s.ID, "method", env.Method, "error", err)
		}
		reply(result, err)
	}()
}
