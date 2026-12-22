// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/devbuild"
)

// devBuilds offers each connected dev build the latest build published for
// its own package (🎯T345), over the app channel it already has open. The
// app asks with build_offer, pulls with build_chunk, and hears of a new
// publication from the build_offered push. Spyder decides nothing on the
// app's behalf: the app checks the hash, package, version and signer, and
// Android asks the user before it installs.
type devBuilds struct {
	store devbuild.Store
	mgr   *appchannel.Manager

	mu sync.Mutex
	// followers are sessions that asked for an offer, with the stamp of the
	// publication they last heard about. Only they get pushes: an app that
	// never asked has no updater to hear one.
	followers map[*appchannel.Session]string
}

// devBuildPoll is how often a publication is looked for. `spyder
// publish-build` writes the store directly, so it works whichever daemon
// (supervised or a tree build) is serving.
var devBuildPoll = 2 * time.Second

func newDevBuilds(store devbuild.Store, mgr *appchannel.Manager) *devBuilds {
	return &devBuilds{store: store, mgr: mgr, followers: map[*appchannel.Session]string{}}
}

type chunkParams struct {
	SHA256 string `msgpack:"sha256"`
	Offset int64  `msgpack:"offset"`
	Length int64  `msgpack:"length"`
}

// handle runs only for dial-in sessions: appchannel services app requests on
// no other kind (Session.servesAppRequests), so a launch listener, LAN or
// 0.0.0.0, never serves a build.
func (d *devBuilds) handle(ctx context.Context, s *appchannel.Session, method string, params msgpack.RawMessage) (any, error) {
	if !s.DialIn {
		return nil, &appchannel.RPCError{Code: appchannel.ErrCodeMethodNotFound, Message: "dev builds go only to dial-in sessions"}
	}
	pkg := s.BundleID()
	switch method {
	case appchannel.MethodBuildOffer:
		if !devbuild.ValidPackage(pkg) {
			return nil, &appchannel.RPCError{Code: appchannel.ErrCodeInvalidRequest, Message: "session has no package"}
		}
		d.mu.Lock()
		d.followers[s] = d.store.Stamp(pkg)
		d.mu.Unlock()
		return d.offer(pkg)
	case appchannel.MethodBuildChunk:
		var p chunkParams
		if err := appchannel.UnpackParams(params, &p); err != nil {
			return nil, &appchannel.RPCError{Code: appchannel.ErrCodeInvalidParams, Message: err.Error()}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := d.store.ReadChunk(pkg, p.SHA256, p.Offset, p.Length)
		if err != nil {
			return nil, &appchannel.RPCError{Code: appchannel.ErrCodeInvalidRequest, Message: err.Error()}
		}
		return map[string]any{"data": data}, nil
	}
	return nil, &appchannel.RPCError{Code: appchannel.ErrCodeMethodNotFound, Message: "spyder does not service " + method}
}

// offer is the publication, or nil when there is none.
func (d *devBuilds) offer(pkg string) (any, error) {
	b, err := d.store.Current(pkg)
	if errors.Is(err, devbuild.ErrNone) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// watch pushes build_offered to every follower whose publication changed.
func (d *devBuilds) watch(ctx context.Context) {
	t := time.NewTicker(devBuildPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		live := map[*appchannel.Session]bool{}
		for _, s := range d.mgr.Sessions() {
			live[s] = true
		}
		d.mu.Lock()
		var due []*appchannel.Session
		for s, seen := range d.followers {
			if !live[s] {
				delete(d.followers, s)
				continue
			}
			if stamp := d.store.Stamp(s.BundleID()); stamp != seen {
				d.followers[s] = stamp
				due = append(due, s)
			}
		}
		d.mu.Unlock()
		// Each push has its own goroutine: a follower that stops reading
		// holds up only itself, for at most the channel's write timeout.
		// The round ends before the next, so pushes never pile up.
		var wg sync.WaitGroup
		for _, s := range due {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d.push(s)
			}()
		}
		wg.Wait()
	}
}

func (d *devBuilds) push(s *appchannel.Session) {
	o, err := d.offer(s.BundleID())
	if err != nil {
		slog.Warn("dev build: publication unreadable", "bundle_id", s.BundleID(), "error", err)
		return
	}
	if err := s.Notify(appchannel.PushBuildOffered, o); err != nil {
		slog.Info("dev build: offer push failed", "session_id", s.ID, "error", err)
		return
	}
	slog.Info("dev build: offered", "session_id", s.ID, "bundle_id", s.BundleID(), "offer", o)
}
