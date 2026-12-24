// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package localauth

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"sync"
)

// A session can end while a response to it is still being written: the page's
// Lock button, a passkey removed, the session file deleted. A response that
// streams (it flushes, or takes the connection over) has its request's context
// ended then. That is every feed, present and future, without each handler
// having to ask. A call that answers once is left to finish: it was allowed
// when it was made, and stopping it half way could leave a device half set up.
func serveSession(w http.ResponseWriter, r *http.Request, s *Sessions, id string, next http.Handler) {
	ctx, cancel := context.WithCancel(withSession(r.Context(), id))
	defer cancel()
	watch := sync.OnceFunc(func() {
		// Looked at here too, so that a feed that starts after the end
		// (a slow device lookup before it) sends nothing more.
		if live, _ := s.live(id); !live {
			cancel()
			return
		}
		go func() {
			if s.waitEnd(ctx, id) {
				cancel()
			}
		}()
	})
	next.ServeHTTP(&sessionWriter{ResponseWriter: w, streaming: watch}, r.WithContext(ctx))
}

// sessionWriter calls streaming when a response turns out to be a stream.
type sessionWriter struct {
	http.ResponseWriter
	streaming func()
}

// Unwrap gives http.ResponseController the rest of the writer.
func (w *sessionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush is for handlers that ask for an http.Flusher.
func (w *sessionWriter) Flush() { _ = w.FlushError() }

// FlushError is what http.ResponseController calls.
func (w *sessionWriter) FlushError() error {
	w.streaming()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack is how a WebSocket takes the connection over.
func (w *sessionWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.streaming()
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
