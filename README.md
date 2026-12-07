# huddle

Self-hosted video calls for Cloud in a Bottle, built on [LiveKit](https://livekit.io). The owner creates rooms and
shares secret links; anyone with a link joins from the browser, with no account and no install. Calls can be recorded:
each participant's audio, camera and screen share is saved as its own file, untouched, for compositing or
transcoding later.

## How it works

One container, two processes:

- **livekit-server** (the official static binary, supervised as a child process): the SFU. It forwards media and never
  decodes it. Signaling and its API listen on loopback only.
- **huddle** (Go): the owner dashboard and API, the public join page and token endpoint, a reverse proxy that carries
  LiveKit signaling (`/rtc`) through the Cloud in a Bottle router, and the recorder.

```
browser ──https/wss──▶ CiaB router ──▶ huddle :8080 ──/rtc──▶ livekit-server 127.0.0.1:7880
browser ◀──── WebRTC media, UDP (or ICE-TCP) :7881 ────▶ livekit-server
```

Media skips the router entirely. It goes straight to port 7881, which the manifest publishes over both UDP and TCP
via `[[ports]]`. livekit-server finds the instance's public IP over STUN and also advertises its interface
addresses.

### Call quality

Most of the difference from Jitsi comes from LiveKit's SFU (per-subscriber congestion control, simulcast layer
switching, NACK/PLI handling, and fast ICE restarts on network changes). The client turns on the rest:

- **VP8 simulcast** (180p/360p/720p): each viewer gets the layer their link can carry. A bad connection on one side
  doesn't degrade everyone else.
- **Adaptive stream**: a tile only downloads the resolution it is shown at. **Dynacast**: a sender stops encoding
  layers nobody is watching.
- **Opus with RED** (redundant audio) and DTX: audio survives packet loss that would otherwise cause dropouts.
- **Automatic reconnection**: on a network switch (wifi to cellular), the client resumes the session and shows a
  "reconnecting" banner rather than dropping you.
- The pre-join tracks are published as is, so joining is instant and keeps the camera you picked.

### Networks

| Client network | Path | Quality |
| --- | --- | --- |
| Normal home / office / mobile | UDP to :7881 | Best |
| UDP blocked, outbound TCP allowed | ICE-TCP to :7881 | Good; TCP head-of-line blocking under loss |
| Only 443 allowed (strict corporate, some guest wifi) | **not supported** | |

The last row would need TURN over TLS on port 443, but the router owns 443 and only routes HTTP. The fix belongs
upstream: SNI-based TLS passthrough or termination in the router's Caddy for a `turn.` subdomain, forwarded to
LiveKit's built-in TURN with `external_tls`. Configuring an external TURN provider as a fallback ICE server would
also work.

The media ports need no TLS certificates. WebRTC encrypts media with DTLS-SRTP, and the key fingerprints are
exchanged over the signaling WebSocket, which runs over the router's HTTPS.

## Rooms and links

- Each room has a 128-bit secret; the join link is `https://huddle.<zone>/j/<secret>`. "New link" rotates the
  secret. The old link stops working, and people already in the call stay connected.
- `POST /api/guest/join` trades a valid secret and a display name for a LiveKit token valid for 2 hours. Connected
  clients get refreshed tokens from LiveKit automatically.
- If the owner opens a room link while logged in to the instance, they join as host: they get the record button and
  LiveKit room-admin rights.
- Join pages send `Referrer-Policy: no-referrer`, so the secret never leaks in a `Referer` header.

Public paths (see `cloudinabottle.toml`): `/j`, `/api/guest`, `/rtc`, `/static`, plus `/r` and `/api/shared` for
recordings the owner chooses to share. Everything else (dashboard, room
management, recordings) is owner-only: the router enforces it, and the app checks the router's owner header too.

## Chat

Chat goes through the server rather than peer to peer, so it can be kept. The server stores each message and relays it
to the room as a LiveKit data packet. People who join late, or reload, get everything said so far in the call.
Sending uses a chat-only credential issued at join; it can't join a room. A room's chat is deleted when its call ends
(LiveKit's `room_finished`), with a 48-hour prune as a backstop. Messages are limited to 2000 characters and 20 per
10 seconds per participant.

While a recording runs, its chat is part of it: when the recording stops, the messages sent during it are written
to `chat.json` in the recording folder, each with an `offset_ms` on the same timeline as the tracks.

## Recording

The recorder joins the room as a hidden participant over loopback and subscribes to every track at the highest
simulcast layer. It writes each track's encoded frames straight into a WebM file, with no decoding or re-encoding,
so recording costs very little CPU.

Start and stop from the Rooms page or the host's in-call button, or tick **Record automatically** on a room to record
whenever someone is in it. Everyone in the call sees a REC badge while recording. The join page also warns before
joining when a room records. A recording stops by itself 60 seconds after the last participant leaves.

Files land in archive storage (`$BOTTLE_APP_ARCHIVE_DIR/recordings/<date>_<room>_<id>/`):

```
manifest.json
chat.json                          # messages sent while recording, with offsets
001_guest-x1y2_microphone.webm     # Opus
002_guest-x1y2_camera.webm         # VP8
003_host-a9b8_screen_share.webm
...
```

`manifest.json` lists every track: participant identity and name, source, codec, dimensions, and `start_offset_ms`,
which says when its first frame arrived relative to the session start. Timestamps inside each file start at zero, so
add the offset to place a track on the session timeline. Every publication gets its own file: if someone stops and
restarts a screen share, that's two files. The manifest is rewritten atomically as tracks start and end, so it stays
valid during a recording and after a crash.

Each file is finalized when its track ends: it gets its Duration and a seek index (Cues), so browsers and tools can
scrub through it. While recording, the recorder asks for a video keyframe every 10 seconds, since WebRTC senders
otherwise only send one on request. Each keyframe becomes a seek point.

### Watching and sharing

The **Recordings** page lists every recording with three actions: Watch, Share and Delete. The raw files are still
available for async processing (see the layout above, or `GET /recordings/<id>/archive.zip` as the owner).

**Watch** opens a viewer that plays every track of a recording together, without compositing
anything on the server. One clock drives the session timeline, and each track's video or audio element follows it at
that track's `start_offset_ms`. Drift is corrected with small playback-rate nudges, or a seek for big jumps. If any
track is still loading, the clock waits for it. Screen shares take the stage while they are live, the way they do in
a call. The chat panel replays messages as playback reaches them; click one to jump there. Space plays and pauses, the arrow keys skip 10s, and there are speed controls.

**Share** gives a recording a revocable 128-bit link, `https://huddle.<zone>/r/<secret>`. Anyone with it can
watch in the browser without logging in, chat included. The link exposes the track files plus display names and chat
text, not `manifest.json`, `chat.json` (which hold participant identities) or the download-all zip. **Stop sharing** revokes it immediately. Deleting a recording also kills its
link.

Compositing examples:

```bash
# One participant's camera + mic as a single file (offsets from manifest.json, in seconds)
ffmpeg -itsoffset 0.412 -i 002_guest-x1y2_camera.webm -itsoffset 0.388 -i 001_guest-x1y2_microphone.webm \
  -map 0:v -map 1:a -c copy alice.mkv

# Mix everyone's audio into one track (adelay in ms; aresample fills DTX gaps)
ffmpeg -i 001_a_microphone.webm -i 004_b_microphone.webm -filter_complex \
  "[0:a]aresample=async=1,adelay=388:all=1[a0];[1:a]aresample=async=1,adelay=1210:all=1[a1];[a0][a1]amix=inputs=2:normalize=0" \
  mixed.opus
```

The client publishes VP8 only, so every video file is VP8. H.264 would come from an unexpected client and isn't
recorded; the manifest marks such a track with an error.

## Development

The app is Go; Python is only used for the integration tests.

```bash
just setup   # npm client bundle, uv test deps, pre-commit hooks, playwright chromium
just build   # ./huddle
just check   # gofmt, go vet, go test, ruff, mypy
just test    # full integration suite under the openhost harness (slow; CI runs it on every push)
```

To run the binary outside a container, point `HUDDLE_LIVEKIT_BINARY` at a livekit-server binary. Other settings
come from the standard `BOTTLE_*` env vars, plus `HUDDLE_HTTP_ADDR`, `HUDDLE_RTC_PORT` and `HUDDLE_LIVEKIT_PORT`.

`tests/test_app.py` deploys the real image behind the real router. Two headless chromium participants with fake
cameras join over WebRTC, the test checks each sees the other's video, records, and verifies four WebM files with the
right participants and sources.

### Layout

```
cmd/huddle/          entrypoint: config, supervisor, recorder, HTTP server, shutdown ordering
internal/lkserver/   livekit-server config generation and process supervision
internal/recorder/   per-track WebM recorder and manifest
internal/server/     HTTP handlers, signaling proxy, LiveKit webhook (auto-record)
internal/store/      SQLite: rooms, recordings
web/static/          join page + call client (call.js), owner pages (admin.js for rooms, recordings.js),
                     recording viewer (viewer.js), shared helpers (common.js);
                     livekit-client is vendored at build time
```
