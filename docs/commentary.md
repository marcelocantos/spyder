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
- Trust: audio is taken from loopback listeners and authorized dial-in
  sessions. Sessions on a LAN listener are refused, because what is said
  becomes text in an agent's thread.
- On and off: commentary is on in a debug build whenever Jevons leases it;
  the owner mutes with a three-finger tap. `app_call(method="commentary_set",
  params={"on": false})` mutes from the Mac. `{"on": true, "source": "feed"}`
  with `commentary_feed {pcm: base64}` injects audio through the app's voice
  detector for a check that must not record a room.
