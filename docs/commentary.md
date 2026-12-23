# Commentary stream

Spyder's part of play-test commentary: a dev build that was told to listen
pushes its microphone audio over the app channel, and spyder serves it on
this Mac to the service that turns it into words. Spyder neither transcribes
nor holds a speech key.

The whole design (the app side, the Jevons service, failure modes, cost) is
in ge: `docs/commentary.md`.

- Pushes taken: `mic`, `mic_state`, `mic_context`
  (`internal/appchannel/commentary.go`).
- Stream: one ordered, bounded record in memory (4 MiB, about two minutes of
  one app's audio). Nothing is written to disk.
- Endpoint: `GET /api/v1/commentary_stream?epoch=E&after=N`, NDJSON, for
  callers that send the local credential (`X-Spyder-Local-Auth`) only.
- Trust: audio is taken from loopback listeners and authorized dial-in
  sessions. Sessions on a LAN listener are refused, because what is said
  becomes text in an agent's thread.
- Turning it on: `app_call(method="commentary_set", params={"on": true})`.
  `{"source": "feed"}` with `commentary_feed {pcm: base64}` injects audio
  for a check that must not record a room.
