# Commentary stream

Spyder's part of play-test commentary: a dev build that was told to listen
pushes its microphone audio over the app channel, and spyder serves it on
this Mac to the service that turns it into words. Spyder neither transcribes
nor holds a speech key.

The whole design (the app side, the Jevons service, failure modes, cost) is
in ge: `docs/commentary.md`.

- Pushes taken: `mic`, `mic_state` (`ready` asks for a listener), `mic_speech`
  (a burst of speech starts or stops), `mic_context`
  (`internal/appchannel/commentary.go`).
- Stream: one ordered, bounded record in memory (4 MiB, about two minutes of
  one app's audio). Nothing is written to disk.
- Endpoints, for callers that send the local credential
  (`X-Spyder-Local-Auth`) only:
  - `GET /api/v1/commentary_stream?epoch=E&after=N`: the stream, NDJSON.
  - `POST /api/v1/commentary_heard {session, ready, ttl_ms, reason}`: tells
    the app whether anyone is listening. The app opens its microphone only
    while this lease holds. 404 for a session spyder no longer has.
  - `GET /api/v1/commentary_screenshot?session=S&max_side=N&quality=Q`: the
    app's screen as a JPEG, at most 1280 px on the long side.
    Both calls are refused (403) for a session whose audio spyder would not
    carry. A lease is passed on for at most 10 s.
- Trust: audio is taken from a loopback listener (an app spyder launched on
  a simulator, the desktop, or a USB device through `adb reverse`) and from
  a tailnet dial-in, whose device tailscale vouches for. A LAN listener, a
  loopback dial-in (any process on this Mac) and a LAN dial-in
  (`SPYDER_DIAL_IN_ALLOW`, an address) are refused, because what is said
  becomes text in an agent's thread. Keep the HTTP port on loopback.
- The app's `commentary_*` methods are the owner's (`appchannel.OwnerOnly`):
  they open a microphone, mute it, and put audio of the caller's choosing on
  the way to an agent. `Session.Call` refuses them unless the caller showed
  the local credential, so `app_call`, `app_calls_batch` and `app_exec`
  cannot reach them for anyone else, over MCP or REST. The screenshot
  endpoint's credential is not a secret boundary: `screenshot_app` and
  `screenshot` were open before commentary and still are.
- What an app says about itself (name, version, state, error) is carried as
  plain text on one line, 200 bytes at most. A `mic_context` state over
  16 KiB is dropped, and a kept one counts for its size in the 4 MiB bound.
  Injected audio says `source: feed` on every event.
- On and off: commentary is on in a debug build whenever Jevons leases it;
  the owner mutes with a three-finger tap, and only a tap on the device
  unmutes. For a check that must not record a room, a caller with the
  credential injects audio through the app's voice detector:

  ```sh
  curl -s -H "X-Spyder-Local-Auth: $(cat ~/.spyder/local-auth)" \
    -d '{"session_id":"S","method":"commentary_set","params":{"on":true,"source":"feed"}}' \
    http://127.0.0.1:3030/api/v1/app_call
  ```

  then `commentary_feed {pcm: base64}` the same way.
