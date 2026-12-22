// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

// muteCallTimeout bounds the audio_set_muted call a first take makes.
const muteCallTimeout = 3 * time.Second

// muteTakenDialIn makes a dial-in session silent the first time a lab run
// takes it over. A dev build that dials in on its own is usually the owner
// playing it by hand, and stays audible; the moment an agent's tool call
// resolves that session, the run is a lab run and a lab is quiet. Launched
// sessions are already muted by their launch. An app without
// audio_set_muted has nothing to mute. A failed attempt is logged and tried
// again at the next take, so a lab run is not audible for want of one retry.
func (h *Handler) muteTakenDialIn(s *appchannel.Session) {
	if s == nil || !s.DialIn {
		return
	}
	if !s.Supports("audio_set_muted") {
		// An app that never announced the call has nothing to mute: ask no
		// question it cannot answer, and nothing to retry.
		return
	}
	err := s.TakeOnce(func() error {
		ctx, cancel := context.WithTimeout(context.Background(), muteCallTimeout)
		defer cancel()
		// Already quiet (a self-update carries the mute across the reopen):
		// nothing to do.
		if raw, err := s.Call(ctx, "audio_status", nil, muteCallTimeout); err == nil {
			var st struct {
				Muted bool `msgpack:"muted"`
			}
			if appchannel.UnpackParams(raw, &st) == nil && st.Muted {
				slog.Info("dial-in: session already muted", "session_id", s.ID, "peer", s.Peer)
				return nil
			}
		}
		_, err := s.Call(ctx, "audio_set_muted", map[string]any{"muted": true}, muteCallTimeout)
		var rpc *appchannel.RPCError
		if errors.As(err, &rpc) && rpc.Code == appchannel.ErrCodeUnsupported {
			return nil
		}
		if err == nil {
			slog.Info("dial-in: muted a session a lab run took over", "session_id", s.ID, "peer", s.Peer)
		}
		return err
	})
	if err != nil {
		slog.Warn("dial-in: could not mute a session a lab run took over; it may be audible",
			"session_id", s.ID, "peer", s.Peer, "error", err)
	}
}
