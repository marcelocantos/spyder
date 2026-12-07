// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package pigeonback

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/coder/websocket"
	"github.com/marcelocantos/pigeon"
	"github.com/marcelocantos/pigeon/cwire"
)

// Wire framing on a pigeon `wire/<server>` stream (🎯T93.2). One wire
// message (one WebSocket binary message on the loopback relay) travels as
// one or more pigeon stream messages ("fragments"):
//
//	byte 0   flags: bit 0 (FlagFinal) set on the last fragment of the
//	         wire message; bits 1..7 are reserved (send 0, ignore on receipt)
//	byte 1.. payload, possibly empty
//
// The receiver concatenates payloads until a final fragment. The same
// framing runs both ways. A sender may use any fragment size whose pigeon
// message (flags byte + payload) fits one pigeon record:
// MaxFragmentPayload is the largest payload that does.
const (
	// FlagFinal, MaxFragmentPayload and MaxWireMessage are also recorded in
	// testdata/pigeon-framing.txt. The Go test and the player tool both
	// refuse a change that lands on only one side.
	FlagFinal byte = 0x01

	// MaxFragmentPayload is pigeon's largest record plaintext
	// (cwire.MaxRecordPlaintext = 1 MiB − 17) less the flags byte.
	MaxFragmentPayload = cwire.MaxRecordPlaintext - 1

	// MaxWireMessage bounds one reassembled wire message; it matches the
	// loopback relay's WebSocket read limit.
	MaxWireMessage = 16 << 20
)

// ErrFraming reports a malformed fragment sequence.
var ErrFraming = errors.New("pigeonback: malformed wire framing")

// SendFragmented sends msg through send as fragments of at most maxPayload
// payload bytes each (maxPayload ≤ 0 or > MaxFragmentPayload means
// MaxFragmentPayload). An empty msg is one empty final fragment.
func SendFragmented(send func([]byte) error, msg []byte, maxPayload int) error {
	if maxPayload <= 0 || maxPayload > MaxFragmentPayload {
		maxPayload = MaxFragmentPayload
	}
	for {
		n := min(len(msg), maxPayload)
		frag := make([]byte, 1+n)
		copy(frag[1:], msg[:n])
		msg = msg[n:]
		if len(msg) == 0 {
			frag[0] = FlagFinal
		}
		if err := send(frag); err != nil {
			return err
		}
		if len(msg) == 0 {
			return nil
		}
	}
}

// RecvFragmented reads fragments through recv until a final one and
// returns the reassembled message (non-nil, possibly empty).
func RecvFragmented(ctx context.Context, recv func(context.Context) ([]byte, error)) ([]byte, error) {
	msg := []byte{}
	for {
		frag, err := recv(ctx)
		if err != nil {
			return nil, err
		}
		if len(frag) == 0 {
			return nil, fmt.Errorf("%w: empty fragment", ErrFraming)
		}
		if len(msg)+len(frag)-1 > MaxWireMessage {
			return nil, fmt.Errorf("%w: message exceeds %d bytes", ErrFraming, MaxWireMessage)
		}
		msg = append(msg, frag[1:]...)
		if frag[0]&FlagFinal != 0 {
			return msg, nil
		}
	}
}

// streamConn adapts one pigeon wire stream to streamrelay.MsgConn so the
// relay pipes it exactly like a /ws/wire WebSocket.
type streamConn struct {
	st     *pigeon.Stream
	ctx    context.Context // cancelled by Close/CloseNow: ends a blocked Read
	cancel context.CancelFunc
	sendMu sync.Mutex
	once   sync.Once
}

func newStreamConn(parent context.Context, st *pigeon.Stream) *streamConn {
	ctx, cancel := context.WithCancel(parent)
	return &streamConn{st: st, ctx: ctx, cancel: cancel}
}

func (c *streamConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	unhook := context.AfterFunc(c.ctx, stop)
	defer unhook()
	msg, err := RecvFragmented(rctx, c.st.Recv)
	if err != nil {
		return 0, nil, err
	}
	return websocket.MessageBinary, msg, nil
}

// Write sends one wire message. The message type is not carried: every
// message arrives at the far side as one binary wire message.
func (c *streamConn) Write(_ context.Context, _ websocket.MessageType, data []byte) error {
	if c.ctx.Err() != nil {
		return c.ctx.Err()
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return SendFragmented(c.st.Send, data, MaxFragmentPayload)
}

// CloseNow resets the stream (abortive) and ends any blocked Read.
func (c *streamConn) CloseNow() error {
	c.once.Do(func() { _ = c.st.Reset() })
	c.cancel()
	return nil
}

// Close ends this side's direction cleanly (close record + FIN); the
// player's Recv sees io.EOF.
func (c *streamConn) Close(websocket.StatusCode, string) error {
	c.once.Do(func() { _ = c.st.CloseWrite() })
	c.cancel()
	return nil
}
