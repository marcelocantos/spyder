// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/appchannel"
	"github.com/marcelocantos/spyder/internal/devbuild"
)

// A dev build that asks for an offer gets none, hears of a publication by
// push, and pulls exactly the published bytes; a superseded hash is refused.
func TestDevBuildsOfferPushAndChunks(t *testing.T) {
	old := devBuildPoll
	devBuildPoll = 20 * time.Millisecond
	t.Cleanup(func() { devBuildPoll = old })

	store := devbuild.Store{Root: t.TempDir()}
	mgr := appchannel.NewManager()
	t.Cleanup(mgr.Close)
	builds := newDevBuilds(store, mgr)
	mgr.SetRequestHandler(builds.handle)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go builds.watch(ctx)

	const pkg = "com.squz.game.dev"
	// Dev builds go only to dial-in sessions (the launch case is
	// TestDevBuildsNeverReachALaunchSession).
	d, err := mgr.StartDialIn([]string{"127.0.0.1:0"}, appchannel.DialInConfig{
		Authorize: func(context.Context, net.Conn) (string, error) { return appchannel.DialInLoopback, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	conn, err := net.Dial("tcp", d.Addrs()[0])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	call := func(id uint64, method string, params any) *appchannel.Envelope {
		t.Helper()
		p, _ := appchannel.PackParams(params)
		if err := appchannel.WriteFrame(conn, &appchannel.Envelope{ID: id, Method: method, Params: p}); err != nil {
			t.Fatal(err)
		}
		for {
			env, err := appchannel.ReadFrame(conn)
			if err != nil {
				t.Fatal(err)
			}
			if env.ID == id {
				return env
			}
		}
	}
	call(1, appchannel.MethodHello, appchannel.Hello{AppName: "g", BundleID: pkg})

	if r := call(2, appchannel.MethodBuildOffer, nil); r.Error != nil || !r.IsResponse() || len(r.Result) > 1 {
		t.Fatalf("offer before publication: %+v", r)
	}

	body := bytes.Repeat([]byte{1, 2, 3}, 1000)
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, body, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := store.Publish(apk, devbuild.Identity{Package: pkg, Version: 42}, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	push, err := appchannel.ReadFrame(conn)
	if err != nil || push.Method != appchannel.PushBuildOffered {
		t.Fatalf("push: %v %+v", err, push)
	}
	var offered devbuild.Build
	if err := appchannel.UnpackParams(push.Params, &offered); err != nil || offered != b {
		t.Fatalf("offered %+v (%v), published %+v", offered, err, b)
	}

	var got []byte
	for id := uint64(10); int64(len(got)) < b.Size; id++ {
		r := call(id, appchannel.MethodBuildChunk, map[string]any{"sha256": b.SHA256, "offset": len(got), "length": 1000})
		var c struct {
			Data []byte `msgpack:"data"`
		}
		if r.Error != nil || appchannel.UnpackParams(r.Result, &c) != nil || len(c.Data) == 0 {
			t.Fatalf("chunk: %+v", r)
		}
		got = append(got, c.Data...)
	}
	if !bytes.Equal(got, body) {
		t.Fatal("pulled bytes differ from the publication")
	}
	if r := call(99, appchannel.MethodBuildChunk, map[string]any{"sha256": "00", "offset": 0}); r.Error == nil {
		t.Fatal("served a hash that is not the publication")
	}
}

// A launched app's session, on any listener, is never offered or served a
// build, even when one is published for its package.
func TestDevBuildsNeverReachALaunchSession(t *testing.T) {
	store := devbuild.Store{Root: t.TempDir()}
	mgr := appchannel.NewManager()
	t.Cleanup(mgr.Close)
	builds := newDevBuilds(store, mgr)
	mgr.SetRequestHandler(builds.handle)
	const pkg = "com.squz.game.dev"
	apk := filepath.Join(t.TempDir(), "a.apk")
	if err := os.WriteFile(apk, []byte("apk bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := store.Publish(apk, devbuild.Identity{Package: pkg, Version: 7}, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	l, err := mgr.Start(appchannel.StartParams{Owner: "t", LAN: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)
	conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(l.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	send := func(id uint64, method string, params any) *appchannel.Envelope {
		t.Helper()
		p, _ := appchannel.PackParams(params)
		if err := appchannel.WriteFrame(conn, &appchannel.Envelope{ID: id, Method: method, Params: p}); err != nil {
			t.Fatal(err)
		}
		env, err := appchannel.ReadFrame(conn)
		if err != nil || env.ID != id {
			t.Fatalf("%s: %v %+v", method, err, env)
		}
		return env
	}
	nonce := fmt.Sprintf("%064x", time.Now().UnixNano())
	send(1, appchannel.MethodHello, appchannel.Hello{AppName: "g", BundleID: pkg, Nonce: nonce, LaunchProof: appchannel.LaunchProof(l.LaunchToken(), nonce, pkg)})
	if r := send(2, appchannel.MethodBuildOffer, nil); r.Error == nil || r.Error.Code != appchannel.ErrCodeMethodNotFound {
		t.Fatalf("launch session got an offer: %+v", r)
	}
	if r := send(3, appchannel.MethodBuildChunk, map[string]any{"sha256": b.SHA256, "offset": 0, "length": 4}); r.Error == nil {
		t.Fatalf("launch session got bytes: %+v", r)
	}
}
